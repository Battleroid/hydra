package media

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Battleroid/hls-hydra/internal/core"
)

/* ------------------------------------------------------------------ */
/* decryption                                                          */
/* ------------------------------------------------------------------ */

type keyCache struct {
	mu   sync.Mutex
	keys map[string][]byte
}

func newKeyCache() *keyCache { return &keyCache{keys: map[string][]byte{}} }

func (c *keyCache) get(ctx context.Context, f *fetcher, uri string) ([]byte, error) {
	c.mu.Lock()
	if k, ok := c.keys[uri]; ok {
		c.mu.Unlock()
		return k, nil
	}
	c.mu.Unlock()

	data, _, err := f.get(ctx, uri, "", bodyAny)
	if err != nil {
		return nil, fmt.Errorf("fetching decryption key: %w", err)
	}
	if len(data) != 16 {
		return nil, fmt.Errorf("unexpected AES key length %d", len(data))
	}
	c.mu.Lock()
	c.keys[uri] = data
	c.mu.Unlock()
	return data, nil
}

func decryptAES128(data, key, iv []byte) ([]byte, error) {
	if len(data) == 0 {
		return data, nil
	}
	if len(data)%aes.BlockSize != 0 {
		return nil, errors.New("encrypted segment is not a multiple of the AES block size")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data)

	// HLS pads each segment with PKCS#7.
	pad := int(out[len(out)-1])
	if pad > 0 && pad <= aes.BlockSize && pad <= len(out) {
		out = out[:len(out)-pad]
	}
	return out, nil
}

func ivForSequence(seq uint64) []byte {
	iv := make([]byte, 16)
	binary.BigEndian.PutUint64(iv[8:], seq)
	return iv
}

/* ------------------------------------------------------------------ */
/* segment download                                                    */
/* ------------------------------------------------------------------ */

type segResult struct {
	idx  int
	data []byte
	err  error
}

func segmentConcurrency(n int) int {
	switch {
	case n <= 0:
		return 4
	case n > 32:
		return 32
	}
	return n
}

// downloadSegments fetches segments concurrently but writes them in playlist
// order, so the output is a valid stream even though transfers finish jumbled.
//
// Memory is bounded: segment i is not started until i < next+window, where
// next is the first segment not yet written. Without that, one stalled
// segment lets every later one finish and pile up in memory behind it.
// onWrite, when set, is called after each segment is written, with its size.
func downloadSegments(j *Job, f *fetcher, segs []hlsSegment, keys *keyCache, out *os.File, onWrite func(int)) error {
	conc := segmentConcurrency(j.spec.SegmentConcurrency)
	if j.pieces != nil {
		conc = j.pieces.width() // parallelism follows the proxies leased
	}
	if len(segs) < conc {
		conc = len(segs)
	}
	window := 2 * conc

	ctx, cancel := context.WithCancel(j.ctx)
	defer cancel()

	sem := make(chan struct{}, conc)
	resCh := make(chan segResult, window)
	var written atomic.Int64           // segments written so far (== next)
	advanced := make(chan struct{}, 1) // poked whenever written grows
	var wg sync.WaitGroup

	go func() {
		defer close(resCh)
		defer wg.Wait()
		for i := range segs {
			for int64(i) >= written.Load()+int64(window) {
				select {
				case <-advanced:
				case <-ctx.Done():
					return
				}
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				defer func() { <-sem }()
				data, err := fetchSegmentVia(ctx, f, j.pieces, keys, segs[idx])
				select {
				case resCh <- segResult{idx: idx, data: data, err: err}:
				case <-ctx.Done():
				}
			}(i)
		}
	}()

	pending := map[int][]byte{}
	next := 0
	fail := func(err error) error {
		cancel()
		for range resCh { // drain so the producers can exit
		}
		if j.canceled() {
			return ErrCanceled
		}
		return err
	}
	for r := range resCh {
		if r.err != nil {
			return fail(fmt.Errorf("segment %d/%d: %w", r.idx+1, len(segs), r.err))
		}
		pending[r.idx] = r.data
		if n := int64(len(pending)); n > j.maxPending.Load() {
			j.maxPending.Store(n)
		}
		for {
			data, ok := pending[next]
			if !ok {
				break
			}
			if _, err := out.Write(data); err != nil {
				return fail(fmt.Errorf("writing segment %d: %w", next+1, err))
			}
			delete(pending, next)
			next++
			written.Store(int64(next))
			j.segsDone.Add(1)
			if onWrite != nil {
				onWrite(len(data))
			}
			select {
			case advanced <- struct{}{}:
			default:
			}
		}
	}
	if j.canceled() {
		return ErrCanceled
	}
	if next != len(segs) {
		return fmt.Errorf("only %d of %d segments were written", next, len(segs))
	}
	return nil
}

func fetchSegment(ctx context.Context, f *fetcher, keys *keyCache, seg hlsSegment) ([]byte, error) {
	return fetchSegmentVia(ctx, f, nil, keys, seg)
}

// fetchSegmentVia fetches and decrypts one segment, through pool proxies
// when ps is set. Keys always come through f, the job's own route.
func fetchSegmentVia(ctx context.Context, f *fetcher, ps *pieceSet, keys *keyCache, seg hlsSegment) ([]byte, error) {
	var key []byte
	if seg.Key != nil {
		switch strings.ToUpper(seg.Key.Method) {
		case "AES-128":
			k, err := keys.get(ctx, f, seg.Key.URI)
			if err != nil {
				return nil, err
			}
			key = k
		case "SAMPLE-AES", "SAMPLE-AES-CTR":
			return nil, fmt.Errorf("%w (%s)", ErrDRM, seg.Key.Method)
		default:
			return nil, fmt.Errorf("unsupported encryption method %q", seg.Key.Method)
		}
	}
	decrypt := func(data []byte) ([]byte, error) {
		if key == nil {
			return data, nil
		}
		iv := seg.Key.IV
		if len(iv) != 16 {
			iv = ivForSequence(seg.Seq)
		}
		return decryptAES128(data, key, iv)
	}
	if ps != nil {
		return ps.segment(ctx, seg, decrypt)
	}
	seg.pt.begin(seg.pi, core.CarrierDirect)
	data, err := f.bytes(ctx, seg.URL, seg.ByteRange)
	if err != nil {
		seg.pt.fail(seg.pi)
		return nil, err
	}
	n := int64(len(data))
	seg.pt.add(seg.pi, n)
	seg.pt.kept(seg.pi, core.CarrierDirect, n)
	seg.pt.finish(seg.pi, core.CarrierDirect)
	return decrypt(data)
}

// trackName names a segment track after its work file: video or audio.
func trackName(dest string) string {
	name := strings.TrimSuffix(filepath.Base(dest), ".part")
	if i := strings.IndexByte(name, '.'); i > 0 {
		name = name[:i]
	}
	return name
}

// segmentTrack adds a track for a playlist's segments, ads included (shown
// as skipped), and returns the kept segments tied to their pieces.
func (j *Job) segmentTrack(name string, all, kept []hlsSegment) []hlsSegment {
	tk := j.pm.addTrack(name, "seconds", len(all))
	for i, s := range all {
		tk.span(i, s.Start, s.Start+s.Duration, 0)
	}
	idx := segIndex(all, kept)
	used := make([]bool, len(all))
	out := make([]hlsSegment, len(kept))
	for i, s := range kept {
		s.pt, s.pi = tk, idx[i]
		if idx[i] >= 0 {
			used[idx[i]] = true
		} else {
			s.pt = nil
		}
		out[i] = s
	}
	for i, u := range used {
		if !u {
			tk.skip(i)
		}
	}
	return out
}

/* ------------------------------------------------------------------ */
/* track download                                                      */
/* ------------------------------------------------------------------ */

// hlsChoice is a resolved media playlist plus what the master paired with it.
type hlsChoice struct {
	pl        *hlsPlaylist
	audio     *hlsRendition  // separate audio rendition for the chosen variant
	subs      []hlsRendition // the chosen variant's subtitle group
	audioOnly bool           // the URL was an audio-only master
}

func loadHLS(j *Job, f *fetcher, u string) (*hlsPlaylist, error) {
	text, final, err := f.text(j.ctx, u)
	if err != nil {
		return nil, fmt.Errorf("loading playlist: %w", err)
	}
	// Relative URIs resolve against where the playlist was served from, not
	// where it was requested: CDNs redirect manifests to tokenised paths.
	return parseHLSPlaylist(text, final)
}

// resolveHLSMedia loads a playlist and, when it is a master, follows the best
// variant (see pickVariant). It also reports the audio rendition that variant
// pairs with, so a caller handed only a master URL still ends up with sound.
// An audio-only master (renditions but no EXT-X-STREAM-INF) resolves to the
// audio rendition itself.
func resolveHLSMedia(j *Job, f *fetcher, playlistURL string) (*hlsChoice, error) {
	pl, err := loadHLS(j, f, playlistURL)
	if err != nil {
		return nil, err
	}
	if !pl.IsMaster || len(pl.Segments) > 0 {
		return &hlsChoice{pl: pl}, nil
	}
	if m := pl.drmMethod(); m != "" {
		return nil, fmt.Errorf("%w (%s)", ErrDRM, m)
	}

	best := pickVariant(pl.Variants, j.spec.Quality)
	audio := pickAudio(pl, best)
	if best == nil {
		if audio == nil || audio.URI == "" {
			return nil, errors.New("master playlist has no usable variants")
		}
		inner, err := loadHLS(j, f, audio.URI)
		if err != nil {
			return nil, err
		}
		return &hlsChoice{pl: inner, audioOnly: true}, nil
	}
	j.logf("info", "picked variant %dx%d @ %d bps", best.Width, best.Height, best.Bandwidth)

	inner, err := loadHLS(j, f, best.URL)
	if err != nil {
		return nil, err
	}
	ch := &hlsChoice{pl: inner, audio: audio}
	if best.SubGroup != "" {
		for _, r := range pl.SubRenditions[best.SubGroup] {
			if r.URI != "" && !r.Forced {
				ch.subs = append(ch.subs, r)
			}
		}
	}
	return ch, nil
}

// writeRun assembles one run: its init segment, then its media segments.
// Progress is recorded beside dest every few segments, so a later Run of
// the same job continues after the last recorded segment (resume.go).
func writeRun(j *Job, f *fetcher, keys *keyCache, run []hlsSegment, dest string) (err error) {
	key := runKey(run)
	st := loadRun(dest, key)
	var file *os.File
	if st != nil {
		file, err = os.OpenFile(dest, os.O_RDWR, 0)
		if err == nil {
			err = file.Truncate(st.Offset)
		}
		if err == nil {
			_, err = file.Seek(st.Offset, io.SeekStart)
		}
	} else {
		st = &runState{Key: key}
		file, err = os.Create(dest)
	}
	if err != nil {
		if file != nil {
			_ = file.Close()
		}
		return fmt.Errorf("creating %s: %w", filepath.Base(dest), err)
	}
	defer func() {
		if cerr := file.Close(); err == nil {
			err = cerr
		}
	}()
	saved := *st
	record := func() {
		if *st != saved && file.Sync() == nil && st.save(dest) == nil {
			saved = *st
		}
	}
	defer func() {
		if err != nil {
			record() // what got written stays for the next attempt
		}
	}()
	if st.Done > 0 || st.Offset > 0 {
		j.segsDone.Add(int64(st.Done))
		j.addBytes(int(st.Offset))
		for _, s := range run[:st.Done] {
			s.pt.resumed(s.pi, 0)
		}
		if st.Done > 0 {
			run[0].pt.kept(run[0].pi, core.CarrierDisk, st.Offset)
		}
		if st.Done > 0 {
			j.logf("info", "resuming %s: %d of %d segments are already downloaded", filepath.Base(dest), st.Done, len(run))
		}
	} else if init := run[0].Init; init != nil {
		data, err := fetchSegmentVia(j.ctx, f, j.pieces, keys, *init)
		if err != nil {
			return fmt.Errorf("initialization segment: %w", err)
		}
		if _, err := file.Write(data); err != nil {
			return err
		}
		st.Offset = int64(len(data))
	}
	onWrite := func(n int) {
		st.Done++
		st.Offset += int64(n)
		if st.Done%8 == 0 {
			record()
		}
	}
	if err := downloadSegments(j, f, run[st.Done:], keys, file, onWrite); err != nil {
		return err
	}
	return file.Sync()
}

// concatQuote quotes a path for a concat-demuxer list. Forward slashes avoid
// any question of backslash escaping; single quotes are closed and escaped.
func concatQuote(p string) string {
	return "'" + strings.ReplaceAll(filepath.ToSlash(p), "'", `'\''`) + "'"
}

// downloadHLSPlaylist downloads an already-resolved media playlist, leaving out
// the given ad spans. A playlist with no splices comes out as one file; a
// spliced one becomes one file per run plus a concat list.
func downloadHLSPlaylist(j *Job, f *fetcher, pl *hlsPlaylist, dest string, drop []timeRange) (*hlsTrack, error) {
	if pl.IsLive {
		j.logf("warn", "playlist has no EXT-X-ENDLIST; capturing the current window only")
	}

	segs, tr := selectSegments(pl, drop)
	if len(segs) == 0 {
		return nil, errors.New("every segment in this playlist is marked as an ad break; nothing left to download")
	}
	segs = j.segmentTrack(trackName(dest), pl.Segments, segs)

	keys := newKeyCache()
	runs := splitRuns(segs)
	if len(runs) == 1 {
		if err := writeRun(j, f, keys, runs[0], dest); err != nil {
			return nil, err
		}
		tr.Path = dest
		return tr, nil
	}

	// ffmpeg's concat demuxer needs every part on the same time base. MPEG-TS
	// always uses a 90 kHz clock, but each fMP4 init segment sets its own, and
	// joined as-is, an ad at 30 fps inside 25 fps content plays at the wrong
	// speed and then piles frames up to catch back up. So when the parts bring
	// different init segments, each is first copied (not re-encoded) into
	// MPEG-TS, putting them all on one clock.
	retime := distinctInits(runs) > 1
	j.logf("info", "playlist has %d splices; joining them (retime=%v)", len(runs), retime)

	var list strings.Builder
	for i, run := range runs {
		ext := ".ts"
		if run[0].Init != nil {
			ext = ".mp4"
		}
		p := fmt.Sprintf("%s.run%03d%s", dest, i, ext)
		if err := writeRun(j, f, keys, run, p); err != nil {
			return nil, fmt.Errorf("splice %d of %d: %w", i+1, len(runs), err)
		}
		if retime && run[0].Init != nil {
			ts := fmt.Sprintf("%s.run%03d.ts", dest, i)
			if err := remuxToTS(j, p, ts); err != nil {
				return nil, fmt.Errorf("splice %d of %d: %w", i+1, len(runs), err)
			}
			_ = os.Remove(p) // keep peak disk use at one copy
			p = ts
		}
		fmt.Fprintf(&list, "file %s\n", concatQuote(p))
	}
	listPath := dest + ".concat.txt"
	if err := os.WriteFile(listPath, []byte(list.String()), 0o644); err != nil {
		return nil, err
	}
	tr.Path, tr.List = listPath, true
	return tr, nil
}

/* ------------------------------------------------------------------ */
/* subtitles                                                           */
/* ------------------------------------------------------------------ */

// downloadHLSSubtitle assembles a WebVTT playlist into a single .vtt file.
func downloadHLSSubtitle(j *Job, f *fetcher, playlistURL, dest string) error {
	text, final, err := f.text(j.ctx, playlistURL)
	if err != nil {
		return err
	}
	// Some providers point straight at a .vtt file.
	if !strings.Contains(text, "#EXTM3U") {
		return os.WriteFile(dest, []byte(text), 0o644)
	}
	pl, err := parseHLSPlaylist(text, final)
	if err != nil {
		return err
	}

	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for _, seg := range pl.Segments {
		if j.canceled() {
			return ErrCanceled
		}
		chunk, _, err := f.get(j.ctx, seg.URL, seg.ByteRange, bodyAny)
		if err != nil {
			continue // a missing caption segment should not fail the download
		}
		body := string(chunk)
		// Drop the per-segment WEBVTT header and its X-TIMESTAMP-MAP line.
		body = strings.TrimPrefix(strings.TrimPrefix(body, bom), "WEBVTT")
		lines := strings.Split(body, "\n")
		start := 0
		for start < len(lines) {
			t := strings.TrimSpace(lines[start])
			if t == "" || strings.HasPrefix(t, "X-TIMESTAMP-MAP") {
				start++
				continue
			}
			break
		}
		b.WriteString(strings.Join(lines[start:], "\n"))
		b.WriteString("\n\n")
	}
	return os.WriteFile(dest, []byte(b.String()), 0o644)
}

/* ------------------------------------------------------------------ */
/* entry point                                                         */
/* ------------------------------------------------------------------ */

func runHLS(j *Job) (string, error) {
	f, err := newJobFetcher(j)
	if err != nil {
		return "", err
	}

	audioURL := j.spec.AudioURL
	primaryURL := j.spec.VideoURL
	// No explicit video: auto-pick it from the manifest. Not when the manifest
	// is the audio playlist itself, and not for an audio-only output, or the
	// sound would be fetched a second time as "video".
	if primaryURL == "" && j.spec.URL != audioURL && (audioURL == "" || !audioOnlyExt(fallbackExt(j.spec))) {
		primaryURL = j.spec.URL
	}
	if primaryURL == "" && audioURL == "" {
		return "", errors.New("no playlist to download")
	}

	// Everything that can fail on the manifest happens before the output name
	// is claimed.
	j.setStage(StageReading)
	var videoPl, audioPl *hlsPlaylist
	var autoSubs []hlsRendition
	if primaryURL != "" {
		ch, err := resolveHLSMedia(j, f, primaryURL)
		if err != nil {
			return "", err
		}
		// A master URL with separate audio carries no explicit selection, so
		// adopt the rendition paired with the chosen variant.
		if audioURL == "" && ch.audio != nil && ch.audio.URI != "" {
			audioURL = ch.audio.URI
		}
		if !ch.audioOnly || audioURL == "" {
			videoPl, autoSubs = ch.pl, ch.subs
		}
	}
	if audioURL != "" {
		ch, err := resolveHLSMedia(j, f, audioURL)
		if err != nil {
			return "", fmt.Errorf("audio track: %w", err)
		}
		audioPl = ch.pl
	}
	for _, pl := range []*hlsPlaylist{videoPl, audioPl} {
		if pl != nil {
			if m := pl.drmMethod(); m != "" {
				return "", fmt.Errorf("%w (%s)", ErrDRM, m)
			}
		}
	}

	outPath, err := j.resolveOutput()
	if err != nil {
		return outPath, err
	}

	// Ad spans are collected from whichever playlists mark them and applied to
	// every track, so video and audio stay aligned even when only one of them
	// carries the CUE tags.
	var drop []timeRange
	if j.spec.SkipAds {
		for _, pl := range []*hlsPlaylist{videoPl, audioPl} {
			if pl != nil {
				drop = append(drop, adRanges(pl)...)
			}
		}
	}

	// Count every track's segments up front so the percentage does not jump
	// back when the audio track starts.
	for _, pl := range []*hlsPlaylist{videoPl, audioPl} {
		if pl != nil {
			segs, _ := selectSegments(pl, drop)
			j.segsTotal.Add(int64(len(segs)))
			j.setDurationHint(pl.Duration)
		}
	}

	var video, audio *hlsTrack
	if videoPl != nil {
		j.setStage(StageVideo)
		t, err := downloadHLSPlaylist(j, f, videoPl, filepath.Join(j.tmpDir, "video.part"), drop)
		if err != nil {
			return "", err
		}
		video = t
	}
	if audioPl != nil {
		j.setStage(StageAudio)
		t, err := downloadHLSPlaylist(j, f, audioPl, filepath.Join(j.tmpDir, "audio.part"), drop)
		if err != nil {
			return "", fmt.Errorf("audio track: %w", err)
		}
		audio = t
	}

	// With no video, the audio stream is the sole input to the mux.
	if video == nil {
		video, audio = audio, nil
	}
	j.adBreaks, j.adSeconds = video.AdBreaks, video.AdSeconds
	if j.adBreaks > 0 {
		j.logf("info", "left out %d ad break(s), %.1fs", j.adBreaks, j.adSeconds)
	}
	audioPath, audioList := "", false
	if audio != nil {
		audioPath, audioList = audio.Path, audio.List
	}

	subs := j.downloadSubtitles(f, autoSubs)

	j.setStage(StageMuxing)
	return muxOutput(j, muxInput{
		Video:     video.Path,
		VideoList: video.List,
		Audio:     audioPath,
		AudioList: audioList,
		Subtitles: subs,
		Output:    outPath,
		// Segments are MPEG-TS or bare fMP4 fragments; they always need a
		// container rewrite before the result is a playable file.
		Remux: true,
	})
}

// downloadSubtitles fetches the explicit subtitles, plus the master's when
// EmbedSubtitles is set. Failures are logged, never fatal.
func (j *Job) downloadSubtitles(f *fetcher, auto []hlsRendition) []subtitleFile {
	want := append([]Subtitle(nil), j.spec.Subtitles...)
	if j.spec.EmbedSubtitles && len(want) == 0 {
		for _, r := range auto {
			want = append(want, Subtitle{URL: r.URI, Lang: r.Lang, Name: r.Name})
		}
	}
	var subs []subtitleFile
	for i, s := range want {
		if s.URL == "" {
			continue
		}
		j.setStage(StageSubtitles)
		p := filepath.Join(j.tmpDir, fmt.Sprintf("sub%d.vtt", i))
		if err := downloadHLSSubtitle(j, f, s.URL, p); err != nil {
			if j.canceled() {
				return subs
			}
			j.logf("warn", "subtitle %q failed: %v", s.Lang, err)
			continue
		}
		subs = append(subs, subtitleFile{Path: p, Lang: s.Lang, Name: s.Name})
	}
	return subs
}
