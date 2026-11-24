package web

import (
	"fmt"
	"mime"
	"net/http"
	"path"
	"slices"
	"strings"
)

type crumb struct {
	Label, Href string
}

type entryRow struct {
	Entry
	Kind     string // folder | image | file (the kit's data-kind)
	Href     string // folders open the browser, files open the raw stream
	Download string
	Playable bool
}

type libraryData struct {
	Path     string
	Crumbs   []crumb
	Parent   string
	Rows     []entryRow
	Dirs     int
	Files    int
	UsedText string
}

// imageExt are the extensions the browser may show inline.
var imageExt = map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".webp": "image/webp", ".gif": "image/gif", ".avif": "image/avif"}

// inlineTypes are the only files served inline from the library: media the
// players show. Everything else is sent as an attachment, so a downloaded
// HTML or SVG file is never rendered on this origin.
var inlineTypes = map[string]string{
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime", ".mkv": "video/x-matroska",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".aac": "audio/aac", ".ogg": "audio/ogg", ".opus": "audio/ogg", ".flac": "audio/flac", ".wav": "audio/wav",
}

func libraryHref(rel string) string {
	if rel == "" {
		return "/library"
	}
	return "/library?" + qs("path", rel)
}

func (s *Server) libraryPage(w http.ResponseWriter, r *http.Request) {
	rel := cleanRel(r.URL.Query().Get("path"))
	entries, err := s.d.Library.List(rel)
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	d := libraryData{Path: rel, Parent: parentRel(rel)}
	d.Crumbs = []crumb{{Label: "library", Href: "/library"}}
	if rel != "" {
		acc := ""
		for _, seg := range strings.Split(rel, "/") {
			acc = path.Join(acc, seg)
			d.Crumbs = append(d.Crumbs, crumb{Label: seg, Href: libraryHref(acc)})
		}
	}
	slices.SortFunc(entries, func(a, b Entry) int {
		if a.Dir != b.Dir {
			if a.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	for _, e := range entries {
		row := entryRow{Entry: e}
		epath := cleanRel(e.Path)
		if epath == "" {
			epath = path.Join(rel, e.Name)
			row.Path = epath
		}
		ext := strings.ToLower(path.Ext(e.Name))
		switch {
		case e.Dir:
			row.Kind, row.Href = "folder", libraryHref(epath)
			d.Dirs++
		default:
			row.Kind = "file"
			if _, ok := imageExt[ext]; ok {
				row.Kind = "image"
			}
			row.Href = "/library/raw/" + pathEscape(epath)
			row.Download = row.Href + "?dl=1"
			row.Playable = inlineTypes[ext] != ""
			d.Files++
		}
		d.Rows = append(d.Rows, row)
	}
	title := "Library"
	if rel != "" {
		title = path.Base(rel)
	}
	s.rd.Page(w, r, http.StatusOK, "library/index", Page{Title: title, Scripts: []string{"js/library.js"}, Data: d})
}

func (s *Server) libraryMove(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Could not read the form.")
		return
	}
	from, to := cleanRel(r.PostFormValue("from")), cleanRel(r.PostFormValue("to"))
	back := libraryHref(parentRel(from))
	if from == "" || to == "" {
		s.flashTo(w, r, back, "down", "Could not move", "Both the old and the new path are needed.")
		return
	}
	if err := s.d.Library.Move(from, to); err != nil {
		code, msg := statusFor(err)
		if code == http.StatusInternalServerError {
			s.log.Error("library move", "err", err)
		}
		s.flashTo(w, r, back, "down", "Could not move "+path.Base(from), msg)
		return
	}
	s.flashTo(w, r, libraryHref(parentRel(to)), "ok", "Moved "+path.Base(from), "to "+to)
}

func (s *Server) libraryDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Could not read the form.")
		return
	}
	paths := r.PostForm["path"]
	back := libraryHref(cleanRel(r.PostFormValue("back")))
	if len(paths) == 0 || len(paths) > 200 {
		s.flashTo(w, r, back, "warn", "Nothing selected", "")
		return
	}
	done := 0
	for _, p := range paths {
		if err := s.d.Library.Remove(cleanRel(p)); err != nil {
			code, msg := statusFor(err)
			if code == http.StatusInternalServerError {
				s.log.Error("library remove", "err", err)
			}
			s.flashTo(w, r, back, "down", fmt.Sprintf("Deleted %d, then failed on %s", done, path.Base(p)), msg)
			return
		}
		done++
	}
	s.flashTo(w, r, back, "ok", fmt.Sprintf("Deleted %d %s", done, plural(done, "item", "items")), "")
}

// serveRaw streams a library file with Range support. The path is handed to
// the Library untouched: it decides what is inside the root.
func (s *Server) serveRaw(w http.ResponseWriter, r *http.Request) {
	rel := cleanRel(r.PathValue("path"))
	if rel == "" {
		s.fail(w, r, http.StatusNotFound, "Not found.")
		return
	}
	f, e, err := s.d.Library.Open(rel)
	if err != nil {
		code, msg := statusFor(err)
		if code == http.StatusInternalServerError {
			s.log.Error("library open", "err", err)
		}
		http.Error(w, msg, code)
		return
	}
	defer func() { _ = f.Close() }()
	if e.Dir {
		http.Error(w, "That is a folder.", http.StatusBadRequest)
		return
	}
	name := e.Name
	if name == "" {
		name = path.Base(rel)
	}
	ext := strings.ToLower(path.Ext(name))
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "same-site")
	h.Set("Cache-Control", "private, no-cache")
	ct, inline := inlineTypes[ext]
	if !inline {
		ct, inline = imageExt[ext]
	}
	h.Set("Content-Security-Policy", rawInlineCSP)
	if !inline || r.URL.Query().Get("dl") == "1" {
		if !inline {
			ct = "application/octet-stream"
		}
		h.Set("Content-Security-Policy", rawAttachmentCSP)
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	}
	h.Set("Content-Type", ct)
	http.ServeContent(w, r, name, e.ModTime, f)
}
