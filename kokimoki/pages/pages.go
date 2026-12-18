package pages

import (
	"context"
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
	// When set, the host owns execution deadlines: Config.Timeout and the
	// request-context cancellation watcher are ignored.
	AroundRun func(vm *goja.Runtime, run func() error) error
	// Timeout is the maximum execution time of one page request when
	// AroundRun is nil (0 = no timeout). When it fires, the runtime is
	// interrupted; when the client disconnects, the request context
	// cancellation also interrupts the runtime. Ignored when AroundRun is set.
	Timeout time.Duration
	// Scheme optionally reports the external URL scheme ("http"/"https") for
	// a request behind a TLS-terminating proxy. Nil preserves the default
	// (e.IsTLS(): https only on direct TLS). When it returns "https", default
	// cookies are Secure and ctx.req.url.origin/href use https.
	Scheme func(*http.Request) string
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

	// gen numbers route table builds so per-runtime caches from an older
	// table can be dropped whole.
	gen atomic.Uint64

	// compileCount counts Goja programs compiled by this Pages instance (table
	// builds and lazy module compiles). Per-instance so concurrent tests and
	// multiple Pages instances never observe each other's compiles.
	compileCount atomic.Int64

	lazyMu    sync.Mutex
	lazyCodes map[string]*lazyCompileEntry

	reloadMu sync.Mutex
	// fsMu orders filesystem scans against request handling so a host/test
	// filesystem mutation followed by a request is ordered before watcher
	// scans (and avoids data races with in-memory fs.FS implementations).
	fsMu sync.RWMutex

	watchMu   sync.Mutex
	watchStop chan struct{}
	watchDone chan struct{}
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
	p.fsMu.Lock()
	defer p.fsMu.Unlock()
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()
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
	stopCh := p.watchStop
	doneCh := p.watchDone
	prev := map[string]treeFileStat{}
	_, prev = p.scanTreeChanged(nil)
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				changed, next := p.scanTreeChanged(prev)
				prev = next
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

type treeFileStat struct {
	size    int64
	modTime time.Time
	hash    string
}

// scanTreeChanged compares size and modification time with prev first and only
// re-hashes files that differ (or whose mtime is unavailable, e.g. in-memory
// test filesystems).
func (p *Pages) scanTreeChanged(prev map[string]treeFileStat) (bool, map[string]treeFileStat) {
	p.fsMu.Lock()
	defer p.fsMu.Unlock()
	next := map[string]treeFileStat{}
	changed := false
	if p.cfg.FS == nil {
		return false, next
	}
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
		fi, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		size := fi.Size()
		mt := fi.ModTime()
		if old, ok := prev[rel]; ok && old.size == size && old.modTime.Equal(mt) && !mt.IsZero() {
			next[rel] = old
			return nil
		}
		hash, herr := hashFileStream(p.cfg.FS, rel)
		if herr != nil {
			return nil
		}
		st := treeFileStat{size: size, modTime: mt, hash: hash}
		next[rel] = st
		if old, ok := prev[rel]; !ok || old.hash != hash {
			changed = true
		}
		return nil
	})
	if len(prev) != len(next) {
		changed = true
	} else {
		for k := range next {
			if _, ok := prev[k]; !ok {
				changed = true
				break
			}
		}
	}
	return changed, next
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
	p.fsMu.RLock()
	table := p.table.Load()
	p.fsMu.RUnlock()
	if table == nil {
		return e.Next()
	}

	// Consult the fingerprint table before route matching so fingerprinted
	// asset URLs are never shadowed by [param] routes.
	if se, ok := table.fingerprints[strings.TrimRight(reqPath, "/")]; ok {
		return p.serveStatic(e, table, se, true)
	}

	route, _ := table.matchRoute(reqPath)
	if route != nil {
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
		// A static +404 with no root middleware or root layout needs no
		// runtime at all.
		if table.notFoundTmpl.static && table.rootMiddleware == nil && table.rootLayout == nil {
			resp := newPageResponse()
			resp.status = http.StatusNotFound
			resp.headers.Set("Content-Type", "text/html; charset=utf-8")
			resp.body = table.notFoundTmpl.staticOut
			resp.sent = true
			return p.writeResponse(e, resp)
		}
		state := &requestState{
			p:      p,
			table:  table,
			e:      e,
			path:   reqPath,
			params: map[string]string{},
		}
		return p.runNotFound(e, state, err)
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

func (p *Pages) runNotFound(e *core.RequestEvent, state *requestState, origErr error) error {
	run := p.getRun()
	if run == nil {
		// e.Next() already ran once in handleRequest; return the original
		// result/error instead of advancing the handler chain a second time.
		return origErr
	}
	return p.runWith(e, state, run, func(vm *goja.Runtime) {
		p.executeNotFound(vm, state)
	})
}

func (p *Pages) runWith(e *core.RequestEvent, state *requestState, run func(func(*goja.Runtime) error) error, exec func(*goja.Runtime)) error {
	var reqErr *pageError
	rendered := false
	var snap *pageResponse
	execErr := run(func(vm *goja.Runtime) error {
		// The outermost defer guarantees that nothing can panic out of the
		// function passed to run(): the jsvm pool never clears busy on panic.
		defer func() {
			if r := recover(); r != nil {
				pe := newPageError(500, fmt.Sprintf("pages: panic: %v", r), "", 0)
				reqErr = pe
				if !rendered && (state.resp == nil || !state.resp.sent) {
					p.logPageError(state, pe)
					state.resp = newPageResponse()
					rt := &pageRuntime{state: state, p: p}
					detailed := p.app != nil && p.app.IsDev()
					rt.writeBuiltinErrorPage(&pageError{status: 500, message: "Something went wrong"}, detailed)
					rendered = true
				}
			}
			vm.ClearInterrupt()
			// Snapshot and seal the response before the runtime is returned to
			// the pool; a stale ctx kept in module scope can no longer mutate
			// what Go writes, and later ctx.res calls throw.
			if state.resp != nil {
				state.resp.sealed.Store(true)
				snap = state.resp.clone()
			}
		}()

		func() {
			stop := func() {}
			if p.cfg.AroundRun == nil {
				stop = p.armDeadline(vm, e)
			}
			defer func() {
				r := recover()
				stop()
				if r != nil {
					pe := newPageError(500, fmt.Sprintf("pages: panic: %v", r), "", 0)
					if !rendered && (state.resp == nil || !state.resp.sent) {
						p.safeRenderRequestError(vm, state, pe)
						rendered = true
						reqErr = pe
					}
				}
				vm.ClearInterrupt()
			}()
			vm.ClearInterrupt()
			call := func() error {
				exec(vm)
				return nil
			}
			if p.cfg.AroundRun != nil {
				aerr := callAround(p.cfg.AroundRun, vm, call)
				if aerr != nil {
					pe := newPageError(500, aerr.Error(), "", 0)
					if !rendered && (state.resp == nil || !state.resp.sent) {
						p.safeRenderRequestError(vm, state, pe)
						rendered = true
					}
					reqErr = pe
				}
			} else {
				call()
			}
			if state.resp == nil && !rendered {
				pe := newPageError(500, "pages: request produced no response", "", 0)
				p.safeRenderRequestError(vm, state, pe)
				rendered = true
				reqErr = pe
			}
		}()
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
	if snap == nil {
		state.resp.sealed.Store(true)
		snap = state.resp.clone()
	}
	return p.writeResponse(e, snap)
}

// armDeadline interrupts vm on Config.Timeout or request-context cancellation
// when the host has not supplied AroundRun. Callbacks are serialized with stop
// so no Interrupt can run after run() returns and the runtime is cleared.
func (p *Pages) armDeadline(vm *goja.Runtime, e *core.RequestEvent) func() {
	timeout := p.cfg.Timeout
	var reqCtx context.Context
	if e != nil && e.Request != nil {
		reqCtx = e.Request.Context()
	}
	if timeout <= 0 && (reqCtx == nil || reqCtx.Done() == nil) {
		return func() {}
	}
	var mu sync.Mutex
	stopped := false
	interrupt := func(reason string) {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		vm.Interrupt(reason)
	}
	var stopTimer func() bool
	if timeout > 0 {
		timer := time.AfterFunc(timeout, func() { interrupt("pages: request timeout") })
		stopTimer = timer.Stop
	}
	var stopCtx func() bool
	if reqCtx != nil && reqCtx.Done() != nil {
		stopCtx = context.AfterFunc(reqCtx, func() { interrupt("pages: request cancelled") })
	}
	return func() {
		mu.Lock()
		if stopped {
			mu.Unlock()
			return
		}
		stopped = true
		mu.Unlock()
		if stopTimer != nil {
			stopTimer()
		}
		if stopCtx != nil {
			stopCtx()
		}
	}
}

// safeRenderRequestError renders +error inside the borrowed runtime without
// ever letting a panic escape the executor callback.
func (p *Pages) safeRenderRequestError(vm *goja.Runtime, state *requestState, pe *pageError) {
	defer func() {
		if r := recover(); r != nil {
			p.logPageError(state, pe)
			state.resp = newPageResponse()
			rt := &pageRuntime{state: state, p: p}
			rt.writeBuiltinErrorPage(&pageError{status: 500, message: "Something went wrong"}, false)
		}
	}()
	p.renderRequestError(vm, state, pe)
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
	if !validHTTPStatus(status) {
		status = http.StatusInternalServerError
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

	checkAsync := true
	for _, seg := range strings.Split(rel, "/") {
		if seg == "node_modules" {
			checkAsync = false
			break
		}
	}
	entry.once.Do(func() {
		code, err := p.compileCode(rel, string(raw), stripTS, checkAsync)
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
