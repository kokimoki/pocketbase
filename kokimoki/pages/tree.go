package pages

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"
)

type routeKind int

const (
	routePage routeKind = iota
	routeEndpoint
	routeStatic
)

func (k routeKind) String() string {
	switch k {
	case routePage:
		return "page"
	case routeEndpoint:
		return "endpoint"
	case routeStatic:
		return "static"
	default:
		return "unknown"
	}
}

type routeSeg struct {
	lit   string
	param string // non-empty => [param]
}

type staticEntry struct {
	file    string // actual path relative to pb_pages
	url     string // URL path, groups removed
	hash    string // sha256 hex
	size    int64
	modTime time.Time
	data    []byte // in-memory copy for small files; nil when streamed from FS
}

const staticMemoryLimit = 256 << 10 // files above this are hashed/served by streaming

type routeEntry struct {
	kind        routeKind
	file        string
	pattern     string // URL pattern, e.g. /products/[id]
	name        string
	segments    []routeSeg
	layouts     []string // root first
	middlewares []string // root first
	tmpl        *compiledTemplate
	code        *compiledCode
	static      *staticEntry
}

type privateEntry struct {
	file string
	kind string // template, code, json, raw
	tmpl *compiledTemplate
	code *compiledCode
	raw  []byte
}

type routeTable struct {
	fsys fs.FS
	gen  uint64

	routes       []*routeEntry
	layouts      map[string]*compiledTemplate // folder rel -> compiled layout
	middleware   map[string]*compiledCode     // folder rel -> compiled middleware code
	errorTmpl    *compiledTemplate
	notFoundTmpl *compiledTemplate

	templates    map[string]*compiledTemplate // all public/private templates by rel file
	code         map[string]*compiledCode     // all public code/middleware by rel file
	private      map[string]*privateEntry     // files living under a _private folder
	static       map[string]*staticEntry      // rel file -> static entry
	fingerprints map[string]*staticEntry      // fingerprinted URL -> static entry

	hashes map[string]struct{} // content hashes present in this table

	rootLayout     *compiledTemplate
	rootMiddleware *compiledCode
}

type pageStub struct {
	file string
	dir  string
	base string
	kind string // ets, ejs, md
	raw  []byte
}

type codeStub struct {
	file string
	dir  string
	base string
	ext  string // ts, js
	raw  []byte
}

type staticStub struct {
	file    string
	url     string
	hash    string
	size    int64
	modTime time.Time
	data    []byte
}

func loadStaticStub(fsys fs.FS, rel, url string) (*staticStub, error) {
	f, err := fsys.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st := &staticStub{file: rel, url: url, modTime: fi.ModTime()}
	if fi.Size() >= 0 && fi.Size() <= staticMemoryLimit {
		data, err := io.ReadAll(io.LimitReader(f, staticMemoryLimit+1))
		if err != nil {
			return nil, err
		}
		if len(data) <= staticMemoryLimit {
			st.data = data
			st.size = int64(len(data))
			st.hash = sha256Hex(data)
			return st, nil
		}
		// Stat reported a small file but it grew; hash the rest by streaming.
		h := sha256.New()
		_, _ = h.Write(data)
		n, err := io.Copy(h, f)
		if err != nil {
			return nil, err
		}
		st.size = int64(len(data)) + n
		st.hash = hex.EncodeToString(h.Sum(nil))
		return st, nil
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return nil, err
	}
	st.size = n
	st.hash = hex.EncodeToString(h.Sum(nil))
	return st, nil
}

func hashFileStream(fsys fs.FS, rel string) (string, error) {
	f, err := fsys.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func isCodeOrTemplateExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".ts", ".ets", ".ejs", ".md", ".tsx", ".jsx":
		return true
	}
	return false
}

// isServableStatic is the single rule deciding whether a path under pb_pages
// may be served as a static file.
func isServableStatic(rel string) bool {
	rel = strings.TrimPrefix(rel, "/")
	segs := strings.Split(rel, "/")
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		if i == 0 && seg == ".well-known" {
			continue
		}
		if strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "_") ||
			strings.HasPrefix(seg, "-") || strings.HasPrefix(seg, "+") {
			return false
		}
	}
	if len(segs) == 0 {
		return false
	}
	name := segs[len(segs)-1]
	lower := strings.ToLower(name)
	if isCodeOrTemplateExt(path.Ext(name)) || strings.HasSuffix(lower, ".d.ts") {
		return false
	}
	// Backups/editor leftovers of code or other files are never served.
	if strings.HasSuffix(name, "~") || strings.HasSuffix(lower, ".bak") ||
		strings.HasSuffix(lower, ".orig") || strings.HasSuffix(lower, ".swp") ||
		strings.HasSuffix(lower, ".swo") || strings.HasSuffix(lower, ".save") {
		return false
	}
	// Package metadata, lockfiles and TypeScript config at any level.
	switch lower {
	case "package.json", "package-lock.json", "npm-shrinkwrap.json",
		"tsconfig.json", "pnpm-lock.yaml", "bun.lock", "bun.lockb", "deno.lock":
		return false
	}
	if strings.HasSuffix(lower, ".lock") {
		return false
	}
	return true
}

func routeHitsPocketBase(segs []routeSeg) (string, bool) {
	if len(segs) == 0 {
		return "", false
	}
	parts := make([]string, len(segs))
	for i, s := range segs {
		if s.param != "" {
			parts[i] = "[" + s.param + "]"
		} else {
			parts[i] = s.lit
		}
	}
	u := "/" + strings.Join(parts, "/")
	return u, isPocketBasePath(u)
}

// buildTable walks fsys and builds the route table, compiling templates and code.
func (p *Pages) buildTable(fsys fs.FS) (*routeTable, error) {
	t := &routeTable{
		fsys:         fsys,
		gen:          p.gen.Add(1),
		layouts:      map[string]*compiledTemplate{},
		middleware:   map[string]*compiledCode{},
		templates:    map[string]*compiledTemplate{},
		code:         map[string]*compiledCode{},
		private:      map[string]*privateEntry{},
		static:       map[string]*staticEntry{},
		fingerprints: map[string]*staticEntry{},
		hashes:       map[string]struct{}{},
	}

	var (
		problems        []error
		pages           = map[string]*pageStub{} // key dir+base
		codes           = map[string]*codeStub{} // key dir+base
		privFiles       = map[string][]byte{}
		staticStubs     []*staticStub
		layouts         = map[string]string{} // dir -> rel
		middlewareFiles = map[string]string{}
		errorFile       string
		notFoundFile    string
		walkErr         error
	)

	addProblem := func(file string, line int, format string, args ...any) {
		problems = append(problems, fmt.Errorf("%s: line %d: %s", file, line, fmt.Sprintf(format, args...)))
	}
	recordErr := func(err error) {
		if err != nil {
			problems = append(problems, err)
		}
	}

	walkErr = fs.WalkDir(fsys, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			if rel == "." {
				return err
			}
			addProblem(rel, 1, "reading: %v", err)
			return nil
		}
		if rel == "." {
			return nil
		}
		rel = path.Clean(rel)
		segs := strings.Split(rel, "/")
		name := d.Name()

		// Detect if we are inside a _private folder. Files under any
		// segment named _private are private, regardless of depth.
		inPrivate := false
		inWellKnown := false
		for i, s := range segs {
			if s == "_private" {
				inPrivate = true
			}
			if i == 0 && s == ".well-known" {
				inWellKnown = true
			}
		}

		if d.IsDir() {
			if inWellKnown {
				// Hidden-name rules apply inside .well-known too, except the
				// top-level .well-known folder name itself.
				if name == "node_modules" {
					return fs.SkipDir
				}
				if len(segs) > 1 && (strings.HasPrefix(name, "-") || strings.HasPrefix(name, "+") ||
					strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".")) {
					return fs.SkipDir
				}
				return nil
			}
			if inPrivate {
				if name == "node_modules" {
					return fs.SkipDir
				}
				return nil
			}
			if name == "node_modules" {
				return fs.SkipDir
			}
			if strings.HasPrefix(name, ".") && !(len(segs) == 1 && name == ".well-known") {
				return fs.SkipDir
			}
			if strings.HasPrefix(name, "-") {
				return fs.SkipDir
			}
			if strings.HasPrefix(name, "+") {
				addProblem(rel, 1, "invalid framework directory")
				return fs.SkipDir
			}
			if strings.HasPrefix(name, "_") {
				if name == "_private" {
					return nil
				}
				return fs.SkipDir
			}
			if strings.ContainsAny(name, "[]") {
				if !validParamSegment(name) {
					addProblem(rel, 1, "invalid parameter segment (a parameter must be the whole segment)")
					return fs.SkipDir
				}
			}
			return nil
		}

		// symlinks and non regular files are ignored
		if !d.Type().IsRegular() {
			return nil
		}

		if inWellKnown {
			// Under .well-known only static files are allowed; hidden names
			// and code/template files are never served.
			if !isServableStatic(rel) {
				if isCodeOrTemplateExt(path.Ext(name)) {
					addProblem(rel, 1, "code and template files are not allowed under .well-known")
				}
				return nil
			}
			st, serr := loadStaticStub(fsys, rel, "/"+rel)
			if serr != nil {
				addProblem(rel, 1, "reading: %v", serr)
				return nil
			}
			staticStubs = append(staticStubs, st)
			return nil
		}

		if inPrivate {
			raw, readErr := fs.ReadFile(fsys, rel)
			if readErr != nil {
				addProblem(rel, 1, "reading: %v", readErr)
				return nil
			}
			// Hidden/ignored files inside _private are still not useful; skip
			// only dotfiles and -names. Keep other files for resolve().
			lowerName := strings.ToLower(name)
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "+") {
				if strings.HasSuffix(lowerName, ".tsx") || strings.HasSuffix(lowerName, ".jsx") {
					addProblem(rel, 1, "TSX/JSX components are not supported on this platform")
				}
				return nil
			}
			if strings.HasSuffix(lowerName, ".tsx") || strings.HasSuffix(lowerName, ".jsx") {
				addProblem(rel, 1, "TSX/JSX components are not supported on this platform")
				return nil
			}
			privFiles[rel] = raw
			return nil
		}

		// Ignored names outside routed folders.
		if strings.HasPrefix(name, "-") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			return nil
		}

		// Framework files.
		if strings.HasPrefix(name, "+") {
			dir := parentDir(rel)
			switch {
			case name == "+config.ts" || name == "+config.js" || name == "+config.mjs" || name == "+config.cjs" || name == "+config.ets":
				addProblem(rel, 1, "+config.ts and plugins are not supported on this platform")
			case name == "+layout.ets" || name == "+layout.ejs":
				if prev, ok := layouts[dir]; ok {
					addProblem(rel, 1, "%s and %s both define a layout for the same folder", prev, rel)
				} else {
					layouts[dir] = rel
				}
			case name == "+layout.tsx" || name == "+layout.jsx":
				addProblem(rel, 1, "TSX/JSX templates are not supported on this platform")
			case name == "+layout.md":
				addProblem(rel, 1, "a layout cannot be Markdown")
			case name == "+middleware.ts" || name == "+middleware.js":
				if prev, ok := middlewareFiles[dir]; ok {
					addProblem(rel, 1, "%s and %s both define middleware for the same folder", prev, rel)
				} else {
					middlewareFiles[dir] = rel
				}
			case name == "+middleware.tsx" || name == "+middleware.jsx":
				addProblem(rel, 1, "TSX/JSX files are not supported on this platform")
			case name == "+error.ets" || name == "+error.ejs":
				if dir != "" {
					addProblem(rel, 1, "only allowed at the top of pb_pages")
				} else if errorFile != "" {
					addProblem(rel, 1, "%s and %s both define the error page", errorFile, rel)
				} else {
					errorFile = rel
				}
			case name == "+error.tsx" || name == "+error.jsx":
				addProblem(rel, 1, "TSX/JSX templates are not supported on this platform")
			case name == "+404.ets" || name == "+404.ejs":
				if dir != "" {
					addProblem(rel, 1, "only allowed at the top of pb_pages")
				} else if notFoundFile != "" {
					addProblem(rel, 1, "%s and %s both define the 404 page", notFoundFile, rel)
				} else {
					notFoundFile = rel
				}
			case name == "+404.tsx" || name == "+404.jsx":
				addProblem(rel, 1, "TSX/JSX templates are not supported on this platform")
			default:
				addProblem(rel, 1, "invalid framework file")
			}
			return nil
		}

		lowerName := strings.ToLower(name)
		if strings.HasSuffix(lowerName, ".tsx") || strings.HasSuffix(lowerName, ".jsx") {
			addProblem(rel, 1, "TSX/JSX templates are not supported on this platform")
			return nil
		}
		if strings.HasSuffix(lowerName, ".d.ts") {
			return nil
		}

		dir := parentDir(rel)
		ext := path.Ext(name)
		lowerExt := strings.ToLower(ext)
		base := strings.TrimSuffix(name, ext)

		switch lowerExt {
		case ".ets", ".ejs", ".md":
			if strings.ContainsAny(base, "[]") && !validParamSegment(base) {
				addProblem(rel, 1, "invalid parameter segment (a parameter must be the whole segment)")
				return nil
			}
			key := joinKey(dir, base)
			if prev, ok := pages[key]; ok {
				addProblem(rel, 1, "%s and %s both claim the same URL", prev.file, rel)
				return nil
			}
			raw, readErr := fs.ReadFile(fsys, rel)
			if readErr != nil {
				addProblem(rel, 1, "reading: %v", readErr)
				return nil
			}
			pages[key] = &pageStub{file: rel, dir: dir, base: base, kind: lowerExt[1:], raw: raw}
		case ".ts":
			if strings.HasPrefix(name, "+") {
				addProblem(rel, 1, "invalid framework file")
				return nil
			}
			key := joinKey(dir, base)
			if prev, ok := codes[key]; ok {
				addProblem(rel, 1, "%s and %s both claim the same code URL", prev.file, rel)
				return nil
			}
			raw, readErr := fs.ReadFile(fsys, rel)
			if readErr != nil {
				addProblem(rel, 1, "reading: %v", readErr)
				return nil
			}
			codes[key] = &codeStub{file: rel, dir: dir, base: base, ext: "ts", raw: raw}
		default:
			// Everything else is a static file, subject to the static
			// eligibility rule.
			if !isServableStatic(rel) {
				return nil
			}
			urlSegs, ok := staticURLSegments(rel)
			if !ok {
				addProblem(rel, 1, "invalid static file path")
				return nil
			}
			st, serr := loadStaticStub(fsys, rel, urlPath(urlSegs))
			if serr != nil {
				addProblem(rel, 1, "reading: %v", serr)
				return nil
			}
			staticStubs = append(staticStubs, st)
		}

		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}

	// Compile private files first so includes/resolves can resolve them.
	for rel, raw := range privFiles {
		ext := strings.ToLower(path.Ext(rel))
		entry := &privateEntry{file: rel}
		switch ext {
		case ".ets", ".ejs", ".md":
			tmpl, cerr := p.compileTemplate(rel, string(raw), ext == ".ets", ext == ".md")
			recordErr(cerr)
			entry.kind = "template"
			entry.tmpl = tmpl
			t.templates[rel] = tmpl
			t.hashes[tmpl.hash] = struct{}{}
		case ".ts", ".js":
			code, cerr := p.compileCode(rel, string(raw), ext == ".ts", true)
			recordErr(cerr)
			code.kind = "private"
			entry.kind = "code"
			entry.code = code
			t.code[rel] = code
			t.hashes[code.hash] = struct{}{}
		case ".json":
			entry.kind = "json"
			entry.raw = raw
		default:
			entry.kind = "raw"
			entry.raw = raw
		}
		t.private[rel] = entry
	}

	// Compile layout templates and middleware.
	layoutByDir := map[string]*compiledTemplate{}
	for dir, rel := range layouts {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			addProblem(rel, 1, "reading: %v", err)
			continue
		}
		tmpl, cerr := p.compileTemplate(rel, string(raw), strings.HasSuffix(rel, ".ets"), false)
		recordErr(cerr)
		layoutByDir[dir] = tmpl
		t.layouts[dir] = tmpl
		t.templates[rel] = tmpl
		if tmpl.hash != "" {
			t.hashes[tmpl.hash] = struct{}{}
		}
	}
	t.rootLayout = layoutByDir[""]

	midByDir := map[string]*compiledCode{}
	for dir, rel := range middlewareFiles {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			addProblem(rel, 1, "reading: %v", err)
			continue
		}
		code, cerr := p.compileCode(rel, string(raw), strings.HasSuffix(rel, ".ts"), true)
		recordErr(cerr)
		code.kind = "middleware"
		midByDir[dir] = code
		t.middleware[dir] = code
		t.code[rel] = code
		t.hashes[code.hash] = struct{}{}
	}
	t.rootMiddleware = midByDir[""]

	// Compile +error and +404 templates.
	if errorFile != "" {
		raw, rerr := fs.ReadFile(fsys, errorFile)
		if rerr != nil {
			addProblem(errorFile, 1, "reading: %v", rerr)
		}
		tmpl, cerr := p.compileTemplate(errorFile, string(raw), strings.HasSuffix(errorFile, ".ets"), false)
		recordErr(cerr)
		t.errorTmpl = tmpl
		t.templates[errorFile] = tmpl
		if tmpl.hash != "" {
			t.hashes[tmpl.hash] = struct{}{}
		}
	}
	if notFoundFile != "" {
		raw, rerr := fs.ReadFile(fsys, notFoundFile)
		if rerr != nil {
			addProblem(notFoundFile, 1, "reading: %v", rerr)
		}
		tmpl, cerr := p.compileTemplate(notFoundFile, string(raw), strings.HasSuffix(notFoundFile, ".ets"), false)
		recordErr(cerr)
		t.notFoundTmpl = tmpl
		t.templates[notFoundFile] = tmpl
		if tmpl.hash != "" {
			t.hashes[tmpl.hash] = struct{}{}
		}
	}

	// Build routes for pages, endpoints, and static files.
	canonical := map[string]*routeEntry{}

	addRoute := func(e *routeEntry) {
		key := canonicalKey(e.segments)
		if prev, ok := canonical[key]; ok {
			addProblem(e.file, 1, "route %s is claimed by both %s and %s", e.pattern, prev.file, e.file)
			return
		}
		canonical[key] = e
		t.routes = append(t.routes, e)
	}

	for _, entry := range pages {
		tmpl, cerr := p.compileTemplate(entry.file, string(entry.raw), entry.kind == "ets", entry.kind == "md")
		recordErr(cerr)
		t.templates[entry.file] = tmpl
		t.hashes[tmpl.hash] = struct{}{}

		segs, err := pageSegments(entry.dir, entry.base, false)
		if err != nil {
			addProblem(entry.file, 1, "%v", err)
			continue
		}
		if u, bad := routeHitsPocketBase(segs); bad {
			addProblem(entry.file, 1, "route %s belongs to PocketBase (/api and /_ are reserved)", u)
			continue
		}
		route := &routeEntry{
			kind:        routePage,
			file:        entry.file,
			pattern:     routePathPattern(segs, entry.base == "index", entry.dir),
			name:        entry.base,
			segments:    segs,
			tmpl:        tmpl,
			layouts:     layoutsForDir(entry.dir, layoutByDir),
			middlewares: middlewaresForDir(entry.dir, midByDir),
		}
		if cs, ok := codes[joinKey(entry.dir, entry.base)]; ok {
			code, cerr := p.compileCode(cs.file, string(cs.raw), true, true)
			recordErr(cerr)
			code.kind = "pagecode"
			route.code = code
			t.code[cs.file] = code
			t.hashes[code.hash] = struct{}{}
			delete(codes, joinKey(entry.dir, entry.base))
		}
		addRoute(route)
	}

	for key, cs := range codes {
		code, cerr := p.compileCode(cs.file, string(cs.raw), cs.ext == "ts", true)
		recordErr(cerr)
		code.kind = "endpoint"
		t.code[cs.file] = code
		t.hashes[code.hash] = struct{}{}
		segs, err := pageSegments(cs.dir, cs.base, false)
		if err != nil {
			addProblem(cs.file, 1, "%v", err)
			continue
		}
		if u, bad := routeHitsPocketBase(segs); bad {
			addProblem(cs.file, 1, "route %s belongs to PocketBase (/api and /_ are reserved)", u)
			continue
		}
		route := &routeEntry{
			kind:        routeEndpoint,
			file:        cs.file,
			pattern:     routePathPattern(segs, cs.base == "index", cs.dir),
			name:        cs.base,
			segments:    segs,
			code:        code,
			middlewares: middlewaresForDir(cs.dir, midByDir),
		}
		addRoute(route)
		_ = key
	}

	for _, st := range staticStubs {
		segs, ok := segmentsFromURLPath(st.url, false)
		if !ok {
			addProblem(st.file, 1, "invalid static path")
			continue
		}
		if u, bad := routeHitsPocketBase(segs); bad {
			addProblem(st.file, 1, "route %s belongs to PocketBase (/api and /_ are reserved)", u)
			continue
		}
		se := &staticEntry{
			file:    st.file,
			url:     st.url,
			hash:    st.hash,
			size:    st.size,
			modTime: st.modTime,
			data:    st.data,
		}
		t.static[st.file] = se
		route := &routeEntry{
			kind:     routeStatic,
			file:     st.file,
			pattern:  st.url,
			name:     path.Base(st.file),
			segments: segs,
			static:   se,
		}
		addRoute(route)
	}

	for _, se := range t.static {
		fp := fingerprintURL(se.url, se.hash)
		t.fingerprints[fp] = se
	}

	if len(problems) > 0 {
		return nil, &BuildError{Problems: problems}
	}

	// Sort routes deterministically (most specific first is computed at match,
	// but Routes() should be stable).
	sort.Slice(t.routes, func(i, j int) bool {
		if t.routes[i].pattern != t.routes[j].pattern {
			return t.routes[i].pattern < t.routes[j].pattern
		}
		return t.routes[i].file < t.routes[j].file
	})

	return t, nil
}

func parentDir(rel string) string {
	d := path.Dir(rel)
	if d == "." {
		return ""
	}
	return d
}

func joinKey(dir, base string) string {
	if dir == "" {
		return base
	}
	return dir + "/" + base
}

func validParamSegment(s string) bool {
	if len(s) < 3 || s[0] != '[' || s[len(s)-1] != ']' {
		return false
	}
	inner := s[1 : len(s)-1]
	return inner != "" && !strings.ContainsAny(inner, "[]")
}

func parseNameSegment(s string) (routeSeg, error) {
	if strings.ContainsAny(s, "[]") {
		if !validParamSegment(s) {
			return routeSeg{}, fmt.Errorf("pages: invalid parameter segment %s (a parameter must be the whole segment)", s)
		}
		return routeSeg{param: s[1 : len(s)-1]}, nil
	}
	return routeSeg{lit: s}, nil
}

func isGroupSegment(s string) bool {
	return len(s) > 2 && s[0] == '(' && s[len(s)-1] == ')'
}

// pageSegments builds route segments from a file's folder and base name.
func pageSegments(dir, base string, isStatic bool) ([]routeSeg, error) {
	var segs []routeSeg
	if dir != "" && dir != "." {
		for _, s := range strings.Split(dir, "/") {
			if isGroupSegment(s) {
				continue
			}
			if s == "_private" {
				continue
			}
			if isStatic {
				segs = append(segs, routeSeg{lit: s})
				continue
			}
			seg, err := parseNameSegment(s)
			if err != nil {
				return nil, err
			}
			segs = append(segs, seg)
		}
	}
	if base != "index" {
		seg, err := parseNameSegment(base)
		if err != nil {
			return nil, err
		}
		segs = append(segs, seg)
	}
	return segs, nil
}

// staticURLSegments turns an actual static file path into URL segments with
// groups removed. The filename is always kept literally (even "index").
func staticURLSegments(rel string) ([]routeSeg, bool) {
	var segs []routeSeg
	if dir := parentDir(rel); dir != "" && dir != "." {
		for _, s := range strings.Split(dir, "/") {
			if isGroupSegment(s) {
				continue
			}
			if strings.HasPrefix(s, "_private") {
				return nil, false
			}
			segs = append(segs, routeSeg{lit: s})
		}
	}
	segs = append(segs, routeSeg{lit: path.Base(rel)})
	return segs, true
}

func routePathPattern(segs []routeSeg, isIndex bool, dir string) string {
	if len(segs) == 0 {
		return "/"
	}
	parts := make([]string, len(segs))
	for i, s := range segs {
		if s.param != "" {
			parts[i] = "[" + s.param + "]"
		} else {
			parts[i] = s.lit
		}
	}
	return "/" + strings.Join(parts, "/")
}

func urlPath(segs []routeSeg) string {
	if len(segs) == 0 {
		return "/"
	}
	parts := make([]string, len(segs))
	for i, s := range segs {
		if s.param != "" {
			parts[i] = "[" + s.param + "]"
		} else {
			parts[i] = s.lit
		}
	}
	return "/" + strings.Join(parts, "/")
}

func segmentsFromURLPath(p string, allowEmpty bool) ([]routeSeg, bool) {
	p = strings.TrimRight(p, "/")
	if p == "" || p == "/" {
		return nil, true
	}
	if !strings.HasPrefix(p, "/") {
		return nil, false
	}
	raw := strings.Split(p[1:], "/")
	segs := make([]routeSeg, 0, len(raw))
	for _, s := range raw {
		if s == "" {
			if allowEmpty {
				continue
			}
			return nil, false
		}
		// URL patterns stored in entries are literal. Param matching is done
		// against routeEntry.segments, not here.
		segs = append(segs, routeSeg{lit: s})
	}
	return segs, true
}

func canonicalKey(segs []routeSeg) string {
	if len(segs) == 0 {
		return "/"
	}
	parts := make([]string, len(segs))
	for i, s := range segs {
		if s.param != "" {
			parts[i] = "*"
		} else {
			parts[i] = "L:" + s.lit
		}
	}
	return "/" + strings.Join(parts, "/")
}

func layoutsForDir(dir string, layouts map[string]*compiledTemplate) []string {
	// root first, then each ancestor, then the route's own folder.
	var folders []string
	if dir != "" && dir != "." {
		parts := strings.Split(dir, "/")
		cur := ""
		folders = append(folders, "")
		for _, p := range parts {
			if cur == "" {
				cur = p
			} else {
				cur += "/" + p
			}
			folders = append(folders, cur)
		}
	} else {
		folders = []string{""}
	}
	var out []string
	for _, f := range folders {
		if tmpl, ok := layouts[f]; ok && tmpl != nil {
			out = append(out, tmpl.file)
		}
	}
	return out
}

func middlewaresForDir(dir string, mids map[string]*compiledCode) []string {
	var folders []string
	folders = append(folders, "")
	if dir != "" && dir != "." {
		cur := ""
		for _, p := range strings.Split(dir, "/") {
			if cur == "" {
				cur = p
			} else {
				cur += "/" + p
			}
			folders = append(folders, cur)
		}
	}
	var out []string
	for _, f := range folders {
		if code, ok := mids[f]; ok && code != nil {
			out = append(out, code.file)
		}
	}
	return out
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// matchRoute finds the most specific route matching the URL path.
// It returns nil when nothing matches.
func (t *routeTable) matchRoute(urlPath string) (*routeEntry, []string) {
	// Keep trailing slash equivalence; no redirects.
	trimmed := strings.TrimRight(urlPath, "/")
	if trimmed == "" {
		trimmed = "/"
	}
	var rawSegs []string
	if trimmed != "/" {
		if !strings.HasPrefix(trimmed, "/") {
			return nil, nil
		}
		rawSegs = strings.Split(trimmed[1:], "/")
		for _, s := range rawSegs {
			if s == "" {
				return nil, nil
			}
		}
	}

	var best *routeEntry
	var bestParams []string
	for _, r := range t.routes {
		if len(r.segments) != len(rawSegs) {
			continue
		}
		params := make([]string, len(rawSegs))
		matched := true
		for i, seg := range r.segments {
			if seg.param != "" {
				params[i] = rawSegs[i]
				continue
			}
			if seg.lit != rawSegs[i] {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		if best == nil || moreSpecific(r.segments, best.segments) {
			best = r
			bestParams = params
		}
	}
	if best == nil {
		return nil, nil
	}
	return best, bestParams
}

func matchRouteParams(r *routeEntry, urlPath string) map[string]string {
	trimmed := strings.TrimRight(urlPath, "/")
	if trimmed == "" {
		trimmed = "/"
	}
	out := map[string]string{}
	if trimmed == "/" {
		return out
	}
	rawSegs := strings.Split(strings.TrimPrefix(trimmed, "/"), "/")
	for i, seg := range r.segments {
		if seg.param != "" && i < len(rawSegs) {
			out[seg.param] = rawSegs[i]
		}
	}
	return out
}

// moreSpecific reports whether a beats b. Literal segments beat parameters at
// the first differing position; identical shapes never reach here because they
// are startup conflicts.
func moreSpecific(a, b []routeSeg) bool {
	for i := range a {
		aLit := a[i].param == ""
		bLit := b[i].param == ""
		if aLit != bLit {
			return aLit
		}
	}
	return false
}
