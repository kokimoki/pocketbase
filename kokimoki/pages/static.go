package pages

import (
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

var contentTypes = map[string]string{
	".css":   "text/css; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".mjs":   "text/javascript; charset=utf-8",
	".html":  "text/html; charset=utf-8",
	".htm":   "text/html; charset=utf-8",
	".json":  "application/json",
	".txt":   "text/plain; charset=utf-8",
	".md":    "text/markdown; charset=utf-8",
	".csv":   "text/csv; charset=utf-8",
	".xml":   "application/xml; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".gif":   "image/gif",
	".webp":  "image/webp",
	".ico":   "image/x-icon",
	".wasm":  "application/wasm",
	".pdf":   "application/pdf",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".map":   "application/json",
}

func contentTypeFor(filename string) string {
	ext := strings.ToLower(path.Ext(filename))
	if ct, ok := contentTypes[ext]; ok {
		return ct
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

// fingerprintURL inserts the first 12 hex characters of hash into the URL
// filename: /dir/name.ext -> /dir/name.<hash>.ext.
func fingerprintURL(urlPath, hash string) string {
	short := hash
	if len(short) > 12 {
		short = short[:12]
	}
	dir, base := path.Split(urlPath)
	ext := path.Ext(base)
	name := strings.TrimSuffix(base, ext)
	if ext == "" {
		return dir + name + "." + short
	}
	return dir + name + "." + short + ext
}

// safeRelPath validates a path relative to the fs.FS root and rejects any
// traversal, absolute paths or backslashes.
func safeRelPath(p string) (string, bool) {
	p = strings.TrimPrefix(p, "/")
	if p == "" || strings.ContainsRune(p, '\\') {
		return "", false
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || !fs.ValidPath(clean) {
		return "", false
	}
	return clean, true
}

func (p *Pages) serveStatic(e *core.RequestEvent, snap *routeTable, se *staticEntry, fingerprinted bool) error {
	if e.Request.Method != http.MethodGet && e.Request.Method != http.MethodHead {
		return e.Next()
	}
	table := snap
	cur := se
	for attempt := 0; attempt < 2; attempt++ {
		if cur.data != nil {
			// Small files are served from the exact bytes that were hashed, so
			// ETag, Content-Length, fingerprint and body always agree.
			return p.writeStaticData(e, cur, cur.data, fingerprinted)
		}
		rel, ok := safeRelPath(cur.file)
		if !ok {
			return e.NotFoundError("", nil)
		}
		f, err := table.fsys.Open(rel)
		if err != nil {
			return e.NotFoundError("", nil)
		}
		fi, serr := f.Stat()
		if serr != nil || fi.IsDir() {
			f.Close()
			return e.NotFoundError("", nil)
		}
		if fi.Size() == cur.size && fi.ModTime().Equal(cur.modTime) {
			err := p.writeStaticStream(e, cur, f, fingerprinted)
			f.Close()
			return err
		}
		f.Close()
		// The file changed on disk without a reload. Trigger/await a reload
		// and serve from the new table, or refuse if it cannot be refreshed.
		if attempt == 0 {
			_ = p.Reload()
			newTable := p.table.Load()
			if newTable == nil || newTable.gen == table.gen {
				return e.NotFoundError("", nil)
			}
			if fingerprinted {
				trimmed := strings.TrimRight(e.Request.URL.Path, "/")
				fp, ok := newTable.fingerprints[trimmed]
				if !ok || fp.file != cur.file {
					return e.NotFoundError("", nil)
				}
				table = newTable
				cur = fp
			} else {
				newSe := newTable.static[cur.file]
				if newSe == nil {
					return e.NotFoundError("", nil)
				}
				table = newTable
				cur = newSe
			}
			continue
		}
		return e.NotFoundError("", nil)
	}
	return e.NotFoundError("", nil)
}

func (p *Pages) writeStaticData(e *core.RequestEvent, se *staticEntry, data []byte, fingerprinted bool) error {
	etag := `"` + se.hash + `"`
	if inm := e.Request.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, etag) {
		e.Response.Header().Set("ETag", etag)
		e.Response.WriteHeader(http.StatusNotModified)
		return nil
	}
	h := e.Response.Header()
	h.Set("Content-Type", contentTypeFor(se.file))
	h.Set("ETag", etag)
	if fingerprinted {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	h.Set("Content-Length", itoa(int64(len(data))))
	e.Response.WriteHeader(http.StatusOK)
	if e.Request.Method == http.MethodHead {
		return nil
	}
	_, err := e.Response.Write(data)
	return err
}

func (p *Pages) writeStaticStream(e *core.RequestEvent, se *staticEntry, f io.Reader, fingerprinted bool) error {
	etag := `"` + se.hash + `"`
	if inm := e.Request.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, etag) {
		e.Response.Header().Set("ETag", etag)
		e.Response.WriteHeader(http.StatusNotModified)
		return nil
	}
	h := e.Response.Header()
	h.Set("Content-Type", contentTypeFor(se.file))
	h.Set("ETag", etag)
	if fingerprinted {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	h.Set("Content-Length", itoa(se.size))
	e.Response.WriteHeader(http.StatusOK)
	if e.Request.Method == http.MethodHead {
		return nil
	}
	_, err := io.Copy(e.Response, f)
	return err
}

func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "*" || part == etag || strings.TrimPrefix(part, "W/") == etag {
			return true
		}
	}
	return false
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// assetURL resolves path relative to currentFile's folder (or pb_pages when
// starting with '/') and returns a fingerprinted URL when it points at a
// static file in the table; otherwise path is returned unchanged.
func (t *routeTable) assetURL(pathArg, currentFile string) string {
	if pathArg == "" {
		return pathArg
	}
	var rel string
	if strings.HasPrefix(pathArg, "/") {
		cand, ok := safeRelPath(pathArg)
		if !ok {
			return pathArg
		}
		rel = cand
	} else {
		base := parentDir(currentFile)
		joined := pathArg
		if base != "" {
			joined = base + "/" + pathArg
		}
		cand, ok := safeRelPath(joined)
		if !ok {
			return pathArg
		}
		rel = cand
	}
	if se, ok := t.static[rel]; ok {
		return fingerprintURL(se.url, se.hash)
	}
	return pathArg
}

// isSourceFileRel reports whether a path is page/module/template source or a
// framework file, which ctx.res.file never sends.
func isSourceFileRel(rel string) bool {
	for _, seg := range strings.Split(rel, "/") {
		if strings.HasPrefix(seg, "+") {
			return true
		}
	}
	switch strings.ToLower(path.Ext(rel)) {
	case ".ts", ".tsx", ".js", ".jsx", ".ets", ".ejs", ".md":
		return true
	}
	return false
}

// resolveFileInFS resolves a ctx.res.file path relative to pb_pages. It rejects
// any '..' segment, NUL, backslash, absolute path, and source/template files.
// Symlink confinement is delegated to the host's fs.FS.
func resolveFileInFS(fsys fs.FS, p string) (string, bool) {
	if p == "" || strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') ||
		strings.HasPrefix(p, "/") {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", false
		}
	}
	rel, ok := safeRelPath(p)
	if !ok {
		return "", false
	}
	if isSourceFileRel(rel) {
		return "", false
	}
	fi, err := fs.Stat(fsys, rel)
	if err != nil || fi.IsDir() {
		return "", false
	}
	return rel, true
}
