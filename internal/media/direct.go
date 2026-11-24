package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Battleroid/hls-hydra/internal/core"
)

const parallelThreshold = 8 << 20 // only split files worth splitting

func extFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(filepath.Ext(u.Path), "."))
}

// copyRange fetches [start, end] (end < 0: to EOF) into w, resuming from where
// it got to when the connection breaks, under the fetcher's retry policy.
// It returns the number of bytes written. canResume says whether the server
// honours Range; without it a broken stream restarts from zero via reset.
func copyRange(ctx context.Context, f *fetcher, rawURL string, start, end int64, w io.WriterAt, canResume bool, reset func() error) (int64, error) {
	var done int64
	var lastErr error
	for attempt := 0; attempt <= f.retries; attempt++ {
		if attempt > 0 {
			if err := f.sleepBackoff(ctx, attempt); err != nil {
				return done, err
			}
		}
		byteRange := ""
		switch {
		case end >= 0:
			byteRange = fmt.Sprintf("bytes=%d-%d", start+done, end)
		case start+done > 0:
			byteRange = fmt.Sprintf("bytes=%d-", start+done)
		}
		resp, retry, err := f.once(ctx, http.MethodGet, rawURL, byteRange)
		if err != nil {
			if !retry {
				return done, err
			}
			lastErr = err
			continue
		}
		if byteRange != "" && resp.StatusCode != http.StatusPartialContent {
			// The server ignored the range: only usable from the very start.
			if start != 0 || end >= 0 || reset == nil {
				_ = resp.Body.Close()
				return done, errors.New("server stopped honouring range requests")
			}
			f.uncount(done)
			if err := reset(); err != nil {
				_ = resp.Body.Close()
				return 0, err
			}
			done = 0
		}
		if done == 0 && start == 0 && end < 0 && isHTMLContentType(resp) {
			_ = resp.Body.Close()
			return 0, fmt.Errorf("%s returned an HTML page instead of media (blocked or expired link?)", shortURL(rawURL))
		}
		n, err := io.Copy(&offsetWriter{w: w, off: start + done}, f.wrap(ctx, resp.Body))
		_ = resp.Body.Close()
		done += n
		if err == nil {
			return done, nil
		}
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		lastErr = fmt.Errorf("reading %s: %w", shortURL(rawURL), err)
		if !canResume && reset != nil {
			f.uncount(done)
			if rerr := reset(); rerr != nil {
				return 0, rerr
			}
			done = 0
		}
	}
	return done, lastErr
}

func isHTMLContentType(resp *http.Response) bool {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	return strings.Contains(ct, "text/html")
}

// offsetWriter lets several range requests write into one preallocated file.
type offsetWriter struct {
	w   io.WriterAt
	off int64
}

func (o *offsetWriter) Write(p []byte) (int, error) {
	n, err := o.w.WriteAt(p, o.off)
	o.off += int64(n)
	return n, err
}

func downloadStream(j *Job, f *fetcher, rawURL, dest string, ranges bool, size int64) (err error) {
	file, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := file.Close(); err == nil {
			err = cerr
		}
	}()
	w, tk := j.streamTrack(file, size)
	credited := core.CarrierDirect // chunks are credited as they fill; one piece of unknown size only at the end
	if size <= 0 {
		credited = ""
	}
	reset := func() error {
		tk.restart(credited)
		if err := file.Truncate(0); err != nil {
			return err
		}
		_, err := file.Seek(0, io.SeekStart)
		return err
	}
	n, err := copyRange(j.ctx, f, rawURL, 0, -1, w, ranges, reset)
	if err != nil {
		if j.canceled() {
			return ErrCanceled
		}
		return err
	}
	if size <= 0 { // one piece of unknown size: done now
		tk.kept(0, core.CarrierDirect, n)
		tk.finish(0, core.CarrierDirect)
	}
	return file.Sync()
}

func downloadRanged(j *Job, f *fetcher, rawURL, dest string, size int64, parts int) (err error) {
	file, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := file.Close(); err == nil {
			err = cerr
		}
	}()
	if err := file.Truncate(size); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(j.ctx)
	defer cancel()

	chunk := size / int64(parts)
	var wg sync.WaitGroup
	errCh := make(chan error, parts)
	tk := j.pm.addTrack("file", "bytes", parts)

	for i := 0; i < parts; i++ {
		start := int64(i) * chunk
		end := start + chunk - 1
		if i == parts-1 {
			end = size - 1
		}
		tk.span(i, float64(start), float64(end), end-start+1)
		wg.Add(1)
		go func(i int, start, end int64) {
			defer wg.Done()
			tk.begin(i, core.CarrierDirect)
			n, err := copyRange(ctx, f, rawURL, start, end, tk.writer(file, i), true, nil)
			tk.kept(i, core.CarrierDirect, n)
			if err == nil && n != end-start+1 {
				err = fmt.Errorf("range %d-%d came back short (%d bytes)", start, end, n)
			}
			if err != nil {
				tk.fail(i)
				errCh <- err
				cancel()
				return
			}
			tk.finish(i, core.CarrierDirect)
		}(i, start, end)
	}

	wg.Wait()
	close(errCh)
	if j.canceled() {
		return ErrCanceled
	}
	var first error
	for err := range errCh {
		if !errors.Is(err, context.Canceled) {
			return err // the real failure, not a sibling it canceled
		}
		if first == nil {
			first = err
		}
	}
	if first != nil {
		return first
	}
	return file.Sync()
}

func runDirect(j *Job) (string, error) {
	rawURL := j.spec.URL
	if rawURL == "" {
		return "", errors.New("no download URL was provided")
	}
	f, err := newJobFetcher(j)
	if err != nil {
		return "", err
	}

	j.setStage(StageConnecting)
	size, ranges, err := f.probeSize(j.ctx, rawURL)
	if err != nil {
		if j.canceled() {
			return "", ErrCanceled
		}
		var herr *HTTPError
		if errors.As(err, &herr) && herr.Status >= 400 && herr.Status < 500 {
			return "", err
		}
		j.logf("warn", "could not determine size (%v); downloading as a single stream", err)
	}
	if size > 0 {
		j.bytesTotal.Store(size)
	}

	outPath, err := j.resolveOutput()
	if err != nil {
		return outPath, err
	}

	part := filepath.Join(j.tmpDir, "download.part")
	conc := min(max(segmentConcurrency(j.spec.SegmentConcurrency), 1), 16)

	j.setStage(StageDownloading)
	if j.pieces == nil {
		// The plain paths rewrite download.part from scratch: a parts record
		// an earlier pooled attempt left would no longer describe it.
		_ = os.Remove(filepath.Join(j.tmpDir, partsFile))
	}
	switch {
	case j.pieces != nil && ranges && size > 0:
		err = downloadSpread(j, j.pieces, rawURL, part, size)
	case j.pieces != nil:
		err = downloadSpreadStream(j, j.pieces, rawURL, part)
	case ranges && size > parallelThreshold && conc > 1:
		err = downloadRanged(j, f, rawURL, part, size, conc)
	default:
		err = downloadStream(j, f, rawURL, part, ranges, size)
	}
	if err != nil {
		return "", err
	}

	srcExt := extFromURL(rawURL)
	outExt := strings.ToLower(strings.TrimPrefix(filepath.Ext(outPath), "."))
	remux := outExt != "" && !strings.EqualFold(srcExt, outExt)

	j.setStage(StageMuxing)
	return muxOutput(j, muxInput{Video: part, Output: outPath, Remux: remux, RemuxOptional: true})
}
