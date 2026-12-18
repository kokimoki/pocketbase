package pages

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"github.com/dop251/goja"
)

// Config controls the Pages package.
type Config struct {
	// FS is the pb_pages folder. Nil or a missing folder disables Pages.
	FS fs.FS
	// Watch rebuilds the route table when files change (polling watcher).
	Watch bool
	// Env backs ctx.env(name). Nil uses os.LookupEnv.
	Env func(name string) (string, bool)
	// Logger is used for logs. Nil uses app.Logger().
	Logger *slog.Logger
	// AroundRun wraps every page execution on a borrowed runtime. Optional.
	AroundRun func(vm *goja.Runtime, run func() error) error
}

// BuildError wraps every problem found while building the route table (New or
// Reload). Its Problems slice can be iterated to print every line at once, and
// Unwrap allows errors.Is / errors.As / errors.Join semantics.
type BuildError struct {
	Problems []error
}

func (e *BuildError) Error() string {
	if e == nil || len(e.Problems) == 0 {
		return "pages: no build problems"
	}
	lines := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		lines[i] = p.Error()
	}
	return strings.Join(lines, "\n")
}

func (e *BuildError) Unwrap() []error { return e.Problems }

// RouteInfo describes one route in the table for diagnostics and tests.
type RouteInfo struct {
	Path        string
	Kind        string
	File        string
	Name        string
	Layouts     []string
	Middlewares []string
}

// Pages is the built-in file-based pages package.
type Pages struct {
	app    core.App
	cfg    Config
	logger *slog.Logger

	enabled bool
	table   atomic.Pointer[routeTable]

	runMu sync.RWMutex
	run   func(func(*goja.Runtime) error) error

	// compileCount counts Goja programs compiled by this Pages instance (table
	// builds and lazy module compiles). Per-instance so concurrent tests and
	// multiple Pages instances never observe each other's compiles.
	compileCount atomic.Int64

	lazyMu    sync.Mutex
	lazyCodes map[string]*lazyCompileEntry

	watchMu   sync.Mutex
	watchStop chan struct{}
	watchDone chan struct{}
	watchSig  string
}

// New creates the pages package from cfg.FS. A tree that cannot be routed or
// that uses an unsupported feature returns an error.
func New(app core.App, cfg Config) (*Pages, error) {
	logger := cfg.Logger
	if logger == nil && app != nil {
		logger = app.Logger()
	}
	if logger == nil {
		logger = slog.Default()
	}
	p := &Pages{
		app:       app,
		cfg:       cfg,
		logger:    logger,
		lazyCodes: map[string]*lazyCompileEntry{},
	}
	if cfg.FS == nil {
		return p, nil
	}
	if _, err := fs.Stat(cfg.FS, "."); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return p, nil
		}
		return nil, fmt.Errorf("pages: cannot read pb_pages folder: %w", err)
	}
	table, err := p.buildTable(cfg.FS)
	if err != nil {
		return nil, err
	}
	p.table.Store(table)
	p.enabled = true

	if app != nil {
		app.OnServe().BindFunc(func(e *core.ServeEvent) error {
			e.Router.BindFunc(p.handleRequest)
			return e.Next()
		})
		if cfg.Watch {
			p.startWatcher()
			app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
				p.stopWatcher()
				return e.Next()
			})
		}
	}
	return p, nil
}

// OnInit is a no-op: page state is passed as arguments and never installed as
// enumerable globals.
func (p *Pages) OnInit(vm *goja.Runtime) {}

// OnExecutors receives the jsvm executor pool's run function.
func (p *Pages) OnExecutors(run func(func(*goja.Runtime) error) error) {
	if !p.enabled {
		return
	}
	p.runMu.Lock()
	p.run = run
	p.runMu.Unlock()
}

// Reload rebuilds the route table and drops stale compiled entries. On error
// the previous table keeps serving.
func (p *Pages) Reload() error {
	if !p.enabled {
		return nil
	}
	table, err := p.buildTable(p.cfg.FS)
	if err != nil {
		p.logger.Error("[pages] reload failed", slog.String("error", err.Error()))
		return err
	}
	p.table.Store(table)
	// Per-runtime caches prune stale entries lazily when each runtime is next used.
	p.lazyMu.Lock()
	p.lazyCodes = map[string]*lazyCompileEntry{}
	p.lazyMu.Unlock()
	return nil
}

// Routes returns the current route table for diagnostics and tests.
func (p *Pages) Routes() []RouteInfo {
	table := p.table.Load()
	if table == nil {
		return nil
	}
	out := make([]RouteInfo, 0, len(table.routes))
	for _, r := range table.routes {
		out = append(out, RouteInfo{
			Path:        r.pattern,
			Kind:        r.kind.String(),
			File:        r.file,
			Name:        r.name,
			Layouts:     append([]string(nil), r.layouts...),
			Middlewares: append([]string(nil), r.middlewares...),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].File < out[j].File
	})
	return out
}

// Close stops the watcher, if running.
func (p *Pages) Close() {
	p.stopWatcher()
}

func (p *Pages) startWatcher() {
	p.watchStop = make(chan struct{})
	p.watchDone = make(chan struct{})
	p.watchSig = p.treeSignature()
	stopCh := p.watchStop
	doneCh := p.watchDone
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				sig := p.treeSignature()
				p.watchMu.Lock()
				changed := sig != p.watchSig
				if changed {
					p.watchSig = sig
				}
				p.watchMu.Unlock()
				if changed {
					_ = p.Reload() // Reload logs its own build problems and keeps the old table
				}
			}
		}
	}()
}

func (p *Pages) stopWatcher() {
	p.watchMu.Lock()
	stop := p.watchStop
	done := p.watchDone
	p.watchStop = nil
	p.watchDone = nil
	p.watchMu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}

func (p *Pages) treeSignature() string {
	if p.cfg.FS == nil {
		return ""
	}
	var parts []string
	_ = fs.WalkDir(p.cfg.FS, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil || rel == "." {
			return nil
		}
		if d.IsDir() {
			if d.Name() == "node_modules" {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		raw, rerr := fs.ReadFile(p.cfg.FS, rel)
		if rerr != nil {
			return nil
		}
		parts = append(parts, rel+":"+sha256Hex(raw))
		return nil
	})
	sort.Strings(parts)
	return strings.Join(parts, "|")
}

func isPocketBasePath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/") ||
		p == "/_" || strings.HasPrefix(p, "/_/")
}

func isNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *router.ApiError
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusNotFound
	}
	return errors.Is(err, fs.ErrNotExist)
}

// handleRequest is the root router middleware that serves pb_pages routes and
// lets everything else fall through to the app's routes (pb_public, 404, ...).
func (p *Pages) handleRequest(e *core.RequestEvent) error {
	if !p.enabled {
		return e.Next()
	}
	reqPath := e.Request.URL.Path
	if isPocketBasePath(reqPath) {
		return e.Next()
	}
	table := p.table.Load()
	if table == nil {
		return e.Next()
	}

	route, _ := table.matchRoute(reqPath)
	if route == nil {
		// fingerprinted static URL?
		if se, ok := table.fingerprints[strings.TrimRight(reqPath, "/")]; ok {
			return p.serveStatic(e, table, se, true)
		}
	} else {
		if route.kind == routeStatic {
			if e.Request.Method != http.MethodGet && e.Request.Method != http.MethodHead {
				return e.Next()
			}
			return p.serveStatic(e, table, route.static, false)
		}
		// page or endpoint
		params := matchRouteParams(route, reqPath)
		state := &requestState{
			p:      p,
			table:  table,
			e:      e,
			route:  route,
			path:   reqPath,
			params: params,
		}
		return p.runRequest(e, state)
	}

	err := e.Next()
	if err != nil && isNotFoundErr(err) && !e.Written() &&
		(e.Request.Method == http.MethodGet || e.Request.Method == http.MethodHead) &&
		table.notFoundTmpl != nil {
		state := &requestState{
			p:      p,
			table:  table,
			e:      e,
			path:   reqPath,
			params: map[string]string{},
		}
		return p.runNotFound(e, state)
	}
	return err
}

func (p *Pages) getRun() func(func(*goja.Runtime) error) error {
	p.runMu.RLock()
	defer p.runMu.RUnlock()
	return p.run
}

func (p *Pages) runRequest(e *core.RequestEvent, state *requestState) error {
	run := p.getRun()
	if run == nil {
		state.resp = newPageResponse()
		state.resp.status = 503
		state.resp.headers.Set("Content-Type", "text/plain; charset=utf-8")
		state.resp.body = "pages: JavaScript executors are not ready"
		state.resp.sent = true
		return p.writeResponse(e, state.resp)
	}
	return p.runWith(e, state, run, func(vm *goja.Runtime) {
		p.executeRequest(vm, state)
	})
}

func (p *Pages) runNotFound(e *core.RequestEvent, state *requestState) error {
	run := p.getRun()
	if run == nil {
		return e.Next()
	}
	return p.runWith(e, state, run, func(vm *goja.Runtime) {
		p.executeNotFound(vm, state)
	})
}

func (p *Pages) runWith(e *core.RequestEvent, state *requestState, run func(func(*goja.Runtime) error) error, exec func(*goja.Runtime)) error {
	var reqErr *pageError
	rendered := false
	execErr := run(func(vm *goja.Runtime) error {
		vm.ClearInterrupt()
		defer func() {
			if r := recover(); r != nil {
				pe := newPageError(500, fmt.Sprintf("pages: panic: %v", r), "", 0)
				if !rendered && (state.resp == nil || !state.resp.sent) {
					p.renderRequestError(vm, state, pe)
					rendered = true
					reqErr = pe
				}
			}
			vm.ClearInterrupt()
		}()
		call := func() error {
			exec(vm)
			return nil
		}
		if p.cfg.AroundRun != nil {
			aerr := callAround(p.cfg.AroundRun, vm, call)
			if aerr != nil {
				pe := newPageError(500, aerr.Error(), "", 0)
				if !rendered && (state.resp == nil || !state.resp.sent) {
					p.renderRequestError(vm, state, pe)
					rendered = true
				}
				reqErr = pe
			}
		} else {
			call()
		}
		if state.resp == nil && !rendered {
			pe := newPageError(500, "pages: request produced no response", "", 0)
			p.renderRequestError(vm, state, pe)
			rendered = true
			reqErr = pe
		}
		return nil
	})
	if execErr != nil && reqErr == nil {
		reqErr = newPageError(500, execErr.Error(), "", 0)
	}
	if reqErr != nil && !rendered && (state.resp == nil || !state.resp.sent) {
		// The executor pool itself failed or never rendered anything; there is
		// no borrowed runtime left to render +error, so use the built-in page.
		p.logPageError(state, reqErr)
		state.resp = newPageResponse()
		rt := &pageRuntime{state: state, p: p}
		if p.app != nil && p.app.IsDev() {
			rt.writeBuiltinErrorPage(reqErr, true)
		} else {
			rt.writeBuiltinErrorPage(&pageError{status: 500, message: "Something went wrong"}, false)
		}
		rendered = true
	}
	if state.resp == nil {
		// No response was produced at all (e.g. an AroundRun that neither ran
		// nor failed); treat it as a generic internal error.
		pe := newPageError(500, "pages: request produced no response", "", 0)
		p.logPageError(state, pe)
		state.resp = newPageResponse()
		rt := &pageRuntime{state: state, p: p}
		if p.app != nil && p.app.IsDev() {
			rt.writeBuiltinErrorPage(pe, true)
		} else {
			rt.writeBuiltinErrorPage(&pageError{status: 500, message: "Something went wrong"}, false)
		}
	}
	return p.writeResponse(e, state.resp)
}

func callAround(mw func(*goja.Runtime, func() error) error, vm *goja.Runtime, call func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("pages: AroundRun panic: %v", r)
		}
	}()
	return mw(vm, call)
}

func (p *Pages) writeResponse(e *core.RequestEvent, resp *pageResponse) error {
	if resp == nil {
		return e.Next()
	}
	for k, vals := range resp.headers {
		for _, v := range vals {
			e.Response.Header().Set(k, v)
		}
	}
	for _, c := range resp.cookies {
		http.SetCookie(e.Response, c)
	}
	status := resp.status
	if status == 0 {
		status = http.StatusOK
	}
	if resp.fileRel != "" {
		fsys := resp.fileFS
		if fsys == nil && p.table.Load() != nil {
			fsys = p.table.Load().fsys
		}
		f, err := fsys.Open(resp.fileRel)
		if err != nil {
			e.Response.Header().Set("Content-Type", "text/plain; charset=utf-8")
			e.Response.WriteHeader(http.StatusNotFound)
			_, _ = e.Response.Write([]byte("File not found"))
			return nil
		}
		defer f.Close()
		fi, _ := f.Stat()
		if e.Response.Header().Get("Content-Type") == "" {
			e.Response.Header().Set("Content-Type", contentTypeFor(resp.fileRel))
		}
		if fi != nil {
			e.Response.Header().Set("Content-Length", itoa(fi.Size()))
		}
		e.Response.WriteHeader(status)
		if e.Request.Method == http.MethodHead {
			return nil
		}
		_, err = io.Copy(e.Response, f)
		return err
	}
	if e.Response.Header().Get("Content-Type") == "" {
		e.Response.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	e.Response.WriteHeader(status)
	if e.Request.Method == http.MethodHead {
		return nil
	}
	_, err := e.Response.Write([]byte(resp.body))
	return err
}

// lazyCompileEntry is one in-flight or completed lazy compile. The map lock
// only guards the map lookup/insertion; once.Do runs the compile outside the
// lock so different files compile concurrently while concurrent callers for the
// same file share exactly one compile result (including errors).
type lazyCompileEntry struct {
	once sync.Once
	code *compiledCode
	err  error
}

// lazyCompile compiles modules outside the routed precompiled set (e.g.
// node_modules inside pb_pages) once per file and content hash, however many
// runtimes ask at the same moment.
func (p *Pages) lazyCompile(rel string, raw []byte, stripTS bool) (*compiledCode, error) {
	hash := sha256Hex(raw)
	key := rel + "|" + hash
	p.lazyMu.Lock()
	entry, ok := p.lazyCodes[key]
	if !ok {
		entry = &lazyCompileEntry{}
		p.lazyCodes[key] = entry
	}
	p.lazyMu.Unlock()

	entry.once.Do(func() {
		code, err := p.compileCode(rel, string(raw), stripTS)
		if err != nil {
			entry.err = &pageError{status: 500, message: err.Error(), file: rel}
			return
		}
		code.kind = "module"
		entry.code = code
	})
	if entry.err != nil {
		return nil, entry.err
	}
	return entry.code, nil
}

// keep path import used for future helpers.
var _ = path.Clean
var _ = os.LookupEnv
