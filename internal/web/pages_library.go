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
	Preview  string // folder | image | video | file: what the preview pane can show
	Href     string // folders open the browser, files open the raw stream
	Folder   string // for a folder, the pane fragment that lists it
	Download string
	Playable bool
}

// treeNode is one folder in the tree pane. Branches are loaded when opened
// (GET /library/tree), so a library of thousands of folders costs one
// listing per level the person actually opens.
type treeNode struct {
	Name, Path string
	Open       bool // children are included and shown
	Selected   bool
	Children   []treeNode
}

type libraryData struct {
	Path   string
	Crumbs []crumb
	Parent string
	Rows   []entryRow
	Dirs   int
	Files  int
	Tree   *treeNode // the full page only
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

func folderHref(rel string) string {
	if rel == "" {
		return "/library/folder"
	}
	return "/library/folder?" + qs("path", rel)
}

// loadFolder lists rel into the data the pane renders.
func (s *Server) loadFolder(rel string) (libraryData, error) {
	entries, err := s.d.Library.List(rel)
	if err != nil {
		return libraryData{}, err
	}
	d := libraryData{Path: rel, Parent: parentRel(rel)}
	d.Crumbs = []crumb{{Label: "library", Href: libraryHref("")}}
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
			row.Kind, row.Preview, row.Href, row.Folder = "folder", "folder", libraryHref(epath), folderHref(epath)
			d.Dirs++
		default:
			row.Kind, row.Preview = "file", "file"
			if _, ok := imageExt[ext]; ok {
				row.Kind, row.Preview = "image", "image"
			}
			row.Playable = inlineTypes[ext] != ""
			if row.Playable {
				row.Preview = "video" // the kit's player plays audio in the same element
			}
			row.Href = "/library/raw/" + pathEscape(epath)
			row.Download = row.Href + "?dl=1"
			d.Files++
		}
		d.Rows = append(d.Rows, row)
	}
	return d, nil
}

// folderTree is the tree pane for a page load: the root, the folders on the
// way to rel opened, and rel's own subfolders (already listed in d).
func (s *Server) folderTree(rel string, d libraryData) *treeNode {
	root := &treeNode{Name: "library", Open: true, Selected: rel == ""}
	own := func() (out []treeNode) {
		for _, r := range d.Rows {
			if r.Dir {
				out = append(out, treeNode{Name: r.Name, Path: r.Path})
			}
		}
		return out
	}
	if rel == "" {
		root.Children = own()
		return root
	}
	var level func(dir string) []treeNode
	level = func(dir string) []treeNode {
		listed, err := s.d.Library.List(dir)
		if err != nil {
			return nil
		}
		var out []treeNode
		for _, e := range listed {
			if !e.Dir {
				continue
			}
			p := cleanRel(e.Path)
			if p == "" {
				p = path.Join(dir, e.Name)
			}
			n := treeNode{Name: e.Name, Path: p, Selected: p == rel}
			switch {
			case p == rel:
				n.Children = own()
				n.Open = len(n.Children) > 0
			case strings.HasPrefix(rel, p+"/"):
				n.Children = level(p)
				n.Open = true
			}
			out = append(out, n)
		}
		return out
	}
	root.Children = level("")
	return root
}

func (s *Server) libraryPage(w http.ResponseWriter, r *http.Request) {
	rel := cleanRel(r.URL.Query().Get("path"))
	d, err := s.loadFolder(rel)
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	d.Tree = s.folderTree(rel, d)
	title := "Library"
	if rel != "" {
		title = path.Base(rel)
	}
	s.rd.Page(w, r, http.StatusOK, "library/index", Page{Title: title, Scripts: []string{"js/library.js"}, Data: d})
}

// libraryFolder is the pane for one folder: the toolbar, the list and the
// count. htmx swaps it into the page when a folder opens.
func (s *Server) libraryFolder(w http.ResponseWriter, r *http.Request) {
	rel := cleanRel(r.URL.Query().Get("path"))
	d, err := s.loadFolder(rel)
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	s.rd.Fragment(w, r, http.StatusOK, "library/index", "library.pane", Page{Data: d})
}

// libraryTree answers the tree pane's lazy load: the folders directly inside
// path, as tree items.
func (s *Server) libraryTree(w http.ResponseWriter, r *http.Request) {
	rel := cleanRel(r.URL.Query().Get("path"))
	entries, err := s.d.Library.List(rel)
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	var nodes []treeNode
	for _, e := range entries {
		if !e.Dir {
			continue
		}
		p := cleanRel(e.Path)
		if p == "" {
			p = path.Join(rel, e.Name)
		}
		nodes = append(nodes, treeNode{Name: e.Name, Path: p})
	}
	slices.SortFunc(nodes, func(a, b treeNode) int { return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)) })
	s.rd.Fragment(w, r, http.StatusOK, "library/index", "library.tree.items", Page{Data: nodes})
}

// maxLibraryPaths bounds one move, delete or tally request.
const maxLibraryPaths = 200

// libraryTally is the delete confirmation's numbers for the paths in the
// query: files, folders and bytes the delete would take, and whether a
// download is still writing in one of them.
func (s *Server) libraryTally(w http.ResponseWriter, r *http.Request) {
	paths := r.URL.Query()["path"]
	if len(paths) == 0 || len(paths) > maxLibraryPaths {
		writeJSON(w, http.StatusBadRequest, errBody("Name between 1 and 200 paths."))
		return
	}
	var sum Tally
	for _, p := range paths {
		p = cleanRel(p)
		e, err := s.d.Library.Stat(p)
		if err != nil {
			s.apiErr(w, r, err)
			return
		}
		t, err := s.d.Library.Tally(p)
		if err != nil {
			s.apiErr(w, r, err)
			return
		}
		sum.Files += t.Files
		sum.Dirs += t.Dirs
		sum.Bytes += t.Bytes
		sum.Busy = sum.Busy || t.Busy
		if e.Dir {
			sum.Dirs++
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"files": sum.Files, "dirs": sum.Dirs, "bytes": sum.Bytes, "size": HumanBytes(sum.Bytes), "busy": sum.Busy})
}

// paneAfter answers an htmx move or delete with the folder's new pane and a
// toast, so the list refreshes without a page load. Anything else gets the
// usual redirect with a flash message.
func (s *Server) paneAfter(w http.ResponseWriter, r *http.Request, back, status, title, body string, changed bool) {
	if r.Header.Get("HX-Request") != "true" {
		s.flashTo(w, r, libraryHref(back), status, title, body)
		return
	}
	if !changed && status != "ok" { // nothing moved: leave the page and its dialog as they are
		w.Header().Set("HX-Trigger", toastTrigger(status, title, body))
		w.Header().Set("HX-Reswap", "none")
		w.WriteHeader(http.StatusOK)
		return
	}
	d, err := s.loadFolder(back)
	for err != nil && back != "" { // the folder itself is gone: go up
		back = parentRel(back)
		d, err = s.loadFolder(back)
	}
	if err != nil {
		s.pageErr(w, r, err)
		return
	}
	w.Header().Set("HX-Trigger", toastTrigger(status, title, body))
	w.Header().Set("HX-Push-Url", libraryHref(back))
	s.rd.Fragment(w, r, http.StatusOK, "library/index", "library.pane", Page{Data: d})
}

func (s *Server) libraryMove(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Could not read the form.")
		return
	}
	from, to := cleanRel(r.PostFormValue("from")), cleanRel(r.PostFormValue("to"))
	back := parentRel(from)
	if r.PostForm.Has("back") {
		back = cleanRel(r.PostFormValue("back"))
	}
	if from == "" || to == "" {
		s.paneAfter(w, r, back, "down", "Could not move", "Both the old and the new path are needed.", false)
		return
	}
	if err := s.d.Library.Move(from, to); err != nil {
		code, msg := statusFor(err)
		if code == http.StatusInternalServerError {
			s.log.Error("library move", "err", err)
		}
		s.paneAfter(w, r, back, "down", "Could not move "+path.Base(from), msg, false)
		return
	}
	if !r.PostForm.Has("back") {
		back = parentRel(to)
	}
	s.paneAfter(w, r, back, "ok", "Moved "+path.Base(from), "to "+to, true)
}

func (s *Server) libraryDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Could not read the form.")
		return
	}
	paths := r.PostForm["path"]
	back := cleanRel(r.PostFormValue("back"))
	// recursive is the person's confirmed choice to take folders with everything in them.
	all := r.PostFormValue("recursive") == "1"
	if len(paths) == 0 || len(paths) > maxLibraryPaths {
		s.paneAfter(w, r, back, "warn", "Nothing selected", "", false)
		return
	}
	done := 0
	for _, p := range paths {
		p = cleanRel(p)
		var err error
		if all {
			err = s.d.Library.RemoveAll(p)
		} else {
			err = s.d.Library.Remove(p)
		}
		if err != nil {
			code, msg := statusFor(err)
			if code == http.StatusInternalServerError {
				s.log.Error("library remove", "err", err)
			}
			title := "Could not delete " + path.Base(p)
			if done > 0 {
				title = fmt.Sprintf("Deleted %d, then failed on %s", done, path.Base(p))
			}
			s.paneAfter(w, r, back, "down", title, msg, done > 0)
			return
		}
		done++
	}
	s.paneAfter(w, r, back, "ok", fmt.Sprintf("Deleted %d %s", done, plural(done, "item", "items")), "", true)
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
