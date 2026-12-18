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
	etag := `"` + se.hash + `"`
	if inm := e.Request.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, etag) {
		e.Response.Header().Set("ETag", etag)
		e.Response.WriteHeader(http.StatusNotModified)
		return nil
	}
	rel, ok := safeRelPath(se.file)
	if !ok {
		return e.NotFoundError("", nil)
	}
	f, err := snap.fsys.Open(rel)
	if err != nil {
		return e.NotFoundError("", nil)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		return e.NotFoundError("", nil)
	}
	h := e.Response.Header()
	h.Set("Content-Type", contentTypeFor(rel))
	h.Set("ETag", etag)
	if fingerprinted {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	if se.size > 0 {
		h.Set("Content-Length", itoa(se.size))
	}
	e.Response.WriteHeader(http.StatusOK)
	if e.Request.Method == http.MethodHead {
		return nil
	}
	_, err = io.Copy(e.Response, f)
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

// resolveFileInFS resolves a ctx.res.file path relative to pb_pages.
func resolveFileInFS(fsys fs.FS, p string) (string, bool) {
	rel, ok := safeRelPath(p)
	if !ok {
		return "", false
	}
	fi, err := fs.Stat(fsys, rel)
	if err != nil || fi.IsDir() {
		return "", false
	}
	return rel, true
}
