package pages

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/jsvm"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	"github.com/dop251/goja"
)

func TestReloadPicksUpAddedChangedRemoved(t *testing.T) {
	t.Parallel()
	fsys := mapFS(map[string]string{
		"index.ejs":  `v1`,
		"remove.ejs": `bye`,
	})
	te := newTestEnvFS(t, fsys)
	res := te.req(t, http.MethodGet, "/", nil, nil)
	if b := bodyString(t, res); b != "v1" {
		t.Fatalf("initial=%q", b)
	}
	// changed
	fsys["index.ejs"] = &fstest.MapFile{Data: []byte("v2")}
	if err := te.pages.Reload(); err != nil {
		t.Fatal(err)
	}
	res = te.req(t, http.MethodGet, "/", nil, nil)
	if b := bodyString(t, res); b != "v2" {
		t.Fatalf("changed=%q", b)
	}
	// added
	fsys["new.ejs"] = &fstest.MapFile{Data: []byte("new")}
	if err := te.pages.Reload(); err != nil {
		t.Fatal(err)
	}
	res = te.req(t, http.MethodGet, "/new", nil, nil)
	if b := bodyString(t, res); b != "new" {
		t.Fatalf("added=%q", b)
	}
	// removed
	delete(fsys, "remove.ejs")
	if err := te.pages.Reload(); err != nil {
		t.Fatal(err)
	}
	res = te.req(t, http.MethodGet, "/remove", nil, nil)
	bodyString(t, res)
	if res.StatusCode != 404 {
		t.Fatalf("removed status=%d", res.StatusCode)
	}
}

func TestWatcherReloads(t *testing.T) {
	t.Parallel()
	fsys := mapFS(map[string]string{"index.ejs": `v1`})
	var o envOptions
	o.configure = func(c *Config) { c.Watch = true }
	te := newTestEnvFS(t, fsys, o)
	fsys["index.ejs"] = &fstest.MapFile{Data: []byte("v2")}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		res := te.req(t, http.MethodGet, "/", nil, nil)
		if bodyString(t, res) == "v2" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("watcher did not reload changed file")
}

func TestRuntimeHygieneNoNewGlobals(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"+layout.ejs":   `<html><%- slot() %></html>`,
		"index.ejs":     `<%= data.x %>`,
		"index.ts":      `module.exports = { load(ctx) { return { x: 'ok' } } }`,
		"e.ts":          `module.exports = { get(ctx) { return ctx.res.json({ a: 1 }) } }`,
		"_private/m.ts": `module.exports = { v: 1 }`,
		"use.ejs":       `<% const m = ctx.resolve('m') %><%= m.v %>`,
	})
	run := te.pages.getRun()
	if run == nil {
		t.Fatal("no run")
	}
	var before, after string
	err := run(func(vm *goja.Runtime) error {
		v, err := vm.RunString(`Object.keys(globalThis).sort().join(',')`)
		if err != nil {
			return err
		}
		before = v.String()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/", "/e", "/use"} {
		res := te.req(t, http.MethodGet, p, nil, nil)
		bodyString(t, res)
		if res.StatusCode != 200 {
			t.Fatalf("%s status %d", p, res.StatusCode)
		}
	}
	err = run(func(vm *goja.Runtime) error {
		v, err := vm.RunString(`Object.keys(globalThis).sort().join(',')`)
		if err != nil {
			return err
		}
		after = v.String()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("globals changed:\nbefore=%s\nafter=%s", before, after)
	}
	// The only non-enumerable state Pages adds is one hidden, immutable
	// data property holding the runtime's Go-backed cache object.
	err = run(func(vm *goja.Runtime) error {
		script := `(function () {
			var d = Object.getOwnPropertyDescriptor(globalThis, "` + runtimeCacheProperty + `");
			if (!d || d.enumerable || d.configurable || d.writable || typeof d.value !== "object" || d.value === null) return false;
			for (var k in globalThis) {
				if (k === "` + runtimeCacheProperty + `") return false;
			}
			return true;
		})()`
		v, err := vm.RunString(script)
		if err != nil {
			return err
		}
		if !v.ToBoolean() {
			return errors.New("runtime cache property missing or not hidden/immutable")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestConcurrencyOverflowRuntimes(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"index.ejs": `<%= ctx.req.query('n') %>-<%= 1 + 1 %>`,
	}, envOptions{pool: 2})
	const total = 16
	var wg sync.WaitGroup
	errs := make(chan string, total)
	for i := 0; i < total; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := string(rune('a' + i))
			req := httptest.NewRequest(http.MethodGet, "/?n="+n, nil)
			rec := httptest.NewRecorder()
			te.mux.ServeHTTP(rec, req)
			got := rec.Body.String()
			if rec.Code != 200 || got != n+"-2" {
				errs <- got
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("bad response %q", e)
	}
}

func TestPathConfinement(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pagesDir := filepath.Join(dir, "pb_pages")
	if err := os.MkdirAll(pagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("TOP-SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"include.ejs":     `<%- include('../../secret') %>`,
		"resolve.ejs":     `<% ctx.resolve('../../secret.txt') %>`,
		"file.ts":         `module.exports = { get(ctx) { return ctx.res.file('../../secret.txt') } }`,
		"require.ts":      `module.exports = { get(ctx) { require('../../secret'); return ctx.res.text('no') } }`,
		"private/inc.ejs": `<%- include('../../secret') %>`,
	}
	for name, content := range files {
		full := filepath.Join(pagesDir, name)
		_ = os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	te := newTestEnvFS(t, os.DirFS(pagesDir), envOptions{dev: true})
	for _, p := range []string{"/include", "/resolve", "/file", "/require", "/private/inc"} {
		res := te.req(t, http.MethodGet, p, nil, nil)
		body := bodyString(t, res)
		if strings.Contains(body, "TOP-SECRET") {
			t.Fatalf("%s leaked secret: %q", p, body)
		}
		if res.StatusCode < 400 {
			t.Fatalf("%s unexpectedly succeeded: %d %q", p, res.StatusCode, body)
		}
	}
	// os.DirFS with explicit .. request path should not escape either
	res := te.req(t, http.MethodGet, "/private/inc", nil, nil)
	bodyString(t, res)
	_ = res
}

func TestAroundRunCalledAndCanAbort(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	te := newTestEnv(t, map[string]string{
		"index.ejs": `<% data.ran = true %>ok`,
	}, envOptions{dev: true, configure: func(c *Config) {
		c.AroundRun = func(vm *goja.Runtime, run func() error) error {
			calls.Add(1)
			return run()
		}
	}})
	res := te.req(t, http.MethodGet, "/", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "ok" {
		t.Fatalf("status %d %q", res.StatusCode, b)
	}
	if calls.Load() != 1 {
		t.Fatalf("AroundRun calls=%d, want 1", calls.Load())
	}

	var calls2 atomic.Int32
	te2 := newTestEnv(t, map[string]string{
		"index.ejs": `SHOULDNOTRUN`,
	}, envOptions{dev: true, configure: func(c *Config) {
		c.AroundRun = func(vm *goja.Runtime, run func() error) error {
			calls2.Add(1)
			return errors.New("blocked by host")
		}
	}})
	res = te2.req(t, http.MethodGet, "/", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 500 || strings.Contains(body, "SHOULDNOTRUN") || !strings.Contains(body, "blocked by host") {
		t.Fatalf("abort: %d %q", res.StatusCode, body)
	}
	if calls2.Load() != 1 {
		t.Fatalf("AroundRun abort calls=%d, want 1", calls2.Load())
	}
}

func TestInfiniteLoopInterruptedThroughAroundRun(t *testing.T) {
	t.Parallel()
	var armed atomic.Int32
	var rely atomic.Bool
	rely.Store(true)
	te := newTestEnv(t, map[string]string{
		"loop.ejs": `<% while (true) {} %>`,
		"ok.ejs":   `still-works`,
	}, envOptions{dev: true, configure: func(c *Config) {
		c.AroundRun = func(vm *goja.Runtime, run func() error) error {
			if rely.CompareAndSwap(true, false) {
				timer := time.AfterFunc(30*time.Millisecond, func() {
					armed.Add(1)
					vm.Interrupt("deadline")
				})
				defer timer.Stop()
				return run()
			}
			return run()
		}
	}})
	res := te.req(t, http.MethodGet, "/loop", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 500 {
		t.Fatalf("interrupted loop status=%d body=%q", res.StatusCode, body)
	}
	if armed.Load() == 0 {
		t.Fatal("timer did not interrupt")
	}
	// Same pooled runtime must be clean and usable.
	res = te.req(t, http.MethodGet, "/ok", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "still-works" {
		t.Fatalf("after interrupt: %d %q", res.StatusCode, b)
	}
	run := te.pages.getRun()
	err := run(func(vm *goja.Runtime) error {
		_, err := vm.RunString(`1 + 1`)
		return err
	})
	if err != nil {
		t.Fatalf("runtime not clean after interrupt: %v", err)
	}
}

func TestCompiledProgramCacheOnePerFileAcrossRuntimes(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"+layout.ejs": `<html><%- slot() %></html>`,
		"index.ejs":   `<%= 1 + 1 %>`,
		"e.ts":        `module.exports = { get(ctx) { return ctx.res.text('e') } }`,
	}, envOptions{pool: 2})
	table := te.pages.table.Load()
	progT := table.templates["index.ejs"].program
	progL := table.templates["+layout.ejs"].program
	progC := table.code["e.ts"].program
	if progT == nil || progL == nil || progC == nil {
		t.Fatal("missing compiled program")
	}
	before := te.pages.compileCount.Load()
	if before != 3 {
		t.Fatalf("build compiled %d programs, want 3 (one per file)", before)
	}
	// Force concurrent requests over two pooled runtimes (the overflow pool
	// creates one-off runtimes for the extra goroutines).
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			rec := httptest.NewRecorder()
			te.mux.ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Errorf("status %d", rec.Code)
			}
		}()
	}
	wg.Wait()
	after := te.pages.compileCount.Load()
	if after != before {
		t.Fatalf("programs were recompiled during requests: before=%d after=%d", before, after)
	}
	table2 := te.pages.table.Load()
	if table2.templates["index.ejs"].program != progT || table2.templates["+layout.ejs"].program != progL || table2.code["e.ts"].program != progC {
		t.Fatal("compiled programs changed across runtimes")
	}
}

// compileGate makes the first two concurrent reads of a path wait for each
// other, so two runtimes enter lazyCompile for the same module together.
type compileGate struct {
	mu      sync.Mutex
	arrived int
	release chan struct{}
}

type compileGateFS struct {
	fstest.MapFS
	gates map[string]*compileGate
}

func (f *compileGateFS) ReadFile(name string) ([]byte, error) {
	data, err := f.MapFS.ReadFile(name)
	if err != nil {
		return nil, err
	}
	gate := f.gates[name]
	if gate == nil {
		return data, nil
	}
	gate.mu.Lock()
	gate.arrived++
	ch := gate.release
	if gate.arrived >= 2 && gate.release != nil {
		close(gate.release)
		gate.release = nil
	}
	gate.mu.Unlock()
	if ch != nil {
		<-ch
	}
	return data, nil
}

func TestCompiledProgramCacheConcurrentLazyCompile(t *testing.T) {
	t.Parallel()
	const workers = 16
	fsys := &compileGateFS{
		MapFS: mapFS(map[string]string{
			"+layout.ejs":       `<html><%- slot() %></html>`,
			"fresh.ejs":         `<% const a = require('a'); const b = require('b'); %><%= a.n + b.n %>`,
			"node_modules/a.js": `module.exports = { n: 1 }`,
			"node_modules/b.ts": `const n: number = 2; module.exports = { n }`,
		}),
		gates: map[string]*compileGate{
			"node_modules/a.js": {release: make(chan struct{})},
			"node_modules/b.ts": {release: make(chan struct{})},
		},
	}
	te := newTestEnvFS(t, fsys, envOptions{pool: 2})
	// The build compiles only the two routed files; node_modules stay lazy.
	if got := te.pages.compileCount.Load(); got != 2 {
		t.Fatalf("build compiled %d programs, want 2 (one per routed file)", got)
	}
	before := te.pages.compileCount.Load()
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/fresh", nil)
			rec := httptest.NewRecorder()
			te.mux.ServeHTTP(rec, req)
			if rec.Code != 200 || rec.Body.String() != "<html>3</html>" {
				errs <- fmt.Sprintf("status=%d body=%q", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	after := te.pages.compileCount.Load()
	if got := after - before; got != 2 {
		t.Fatalf("concurrent first requests compiled %d programs, want 2 (one per lazy module file)", got)
	}
	// Later requests reuse the same programs without recompiling.
	res := te.req(t, http.MethodGet, "/fresh", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "<html>3</html>" {
		t.Fatalf("repeat request: status=%d body=%q", res.StatusCode, b)
	}
	if got := te.pages.compileCount.Load(); got != after {
		t.Fatalf("programs recompiled after first requests: before=%d after=%d", after, got)
	}
	te.pages.lazyMu.Lock()
	defer te.pages.lazyMu.Unlock()
	if len(te.pages.lazyCodes) != 2 {
		t.Fatalf("lazy program cache has %d entries, want 2", len(te.pages.lazyCodes))
	}
	for key, entry := range te.pages.lazyCodes {
		if entry.code == nil || entry.code.program == nil {
			t.Fatalf("lazy cache entry %q has no compiled program", key)
		}
	}
}

func TestPublicFallthroughAndPageWins(t *testing.T) {
	t.Parallel()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	pg, err := New(app, Config{FS: mapFS(map[string]string{
		"about.ejs": `from-page`,
		"only.ts":   `module.exports = { get(ctx) { return ctx.res.text('page-endpoint') } }`,
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	pubDir := t.TempDir()
	_ = writeFile(pubDir, "hello.txt", "from-public")
	_ = writeFile(pubDir, "about", "public-about")
	_ = writeFile(pubDir, "only", "public-only")
	app.OnServe().Bind(&hook.Handler[*core.ServeEvent]{
		Func: func(e *core.ServeEvent) error {
			if !e.Router.HasRoute(http.MethodGet, "/{path...}") {
				e.Router.GET("/{path...}", apis.Static(os.DirFS(pubDir), true))
			}
			return e.Next()
		},
		Priority: 999,
	})
	jsvm.MustRegister(app, jsvm.Config{
		HooksDir:      t.TempDir(),
		MigrationsDir: t.TempDir(),
		TypesDir:      t.TempDir(),
		HooksPoolSize: 1,
		OnExecutors:   pg.OnExecutors,
	})
	mux := buildMux(t, app)

	res := doReq(t, mux, http.MethodGet, "/hello.txt", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "from-public" {
		t.Fatalf("public fallthrough: %d %q", res.StatusCode, b)
	}
	res = doReq(t, mux, http.MethodGet, "/about", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "from-page" {
		t.Fatalf("page vs public: %d %q", res.StatusCode, b)
	}
	res = doReq(t, mux, http.MethodGet, "/only", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "page-endpoint" {
		t.Fatalf("endpoint vs public: %d %q", res.StatusCode, b)
	}
	res = doReq(t, mux, http.MethodGet, "/api/health", nil, nil)
	bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("health=%d", res.StatusCode)
	}
}

func TestNoPagesBehavesAsBefore(t *testing.T) {
	t.Parallel()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	pg, err := New(app, Config{FS: nil})
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if pg.enabled || len(pg.Routes()) != 0 {
		t.Fatal("disabled pages should register nothing")
	}
	jsvm.MustRegister(app, jsvm.Config{
		HooksDir:      t.TempDir(),
		MigrationsDir: t.TempDir(),
		TypesDir:      t.TempDir(),
		HooksPoolSize: 1,
		OnInit:        pg.OnInit,
		OnExecutors:   pg.OnExecutors,
	})
	mux := buildMux(t, app)
	res := doReq(t, mux, http.MethodGet, "/", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 404 {
		t.Fatalf("root status=%d body=%q", res.StatusCode, body)
	}
	res = doReq(t, mux, http.MethodGet, "/api/health", nil, nil)
	bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("health=%d", res.StatusCode)
	}
}

func BenchmarkRenderPageWithLayout(b *testing.B) {
	app, err := tests.NewTestApp()
	if err != nil {
		b.Fatal(err)
	}
	defer app.Cleanup()
	pg, err := New(app, Config{FS: mapFS(map[string]string{
		"+layout.ejs": `<html><body><%- slot() %></body></html>`,
		"index.ejs":   `<h1><%= data.name %></h1>`,
		"index.ts":    `module.exports = { load(ctx) { return { name: 'World' } } }`,
	})})
	if err != nil {
		b.Fatal(err)
	}
	defer pg.Close()
	jsvm.MustRegister(app, jsvm.Config{
		HooksDir:      b.TempDir(),
		MigrationsDir: b.TempDir(),
		TypesDir:      b.TempDir(),
		HooksPoolSize: 1,
		OnInit:        pg.OnInit,
		OnExecutors:   pg.OnExecutors,
	})
	mux := buildMuxB(b, app)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 {
			b.Fatalf("status %d", rec.Code)
		}
	}
}

func buildMuxB(b *testing.B, app core.App) http.Handler {
	b.Helper()
	pbRouter, err := apis.NewRouter(app)
	if err != nil {
		b.Fatal(err)
	}
	serveEvent := new(core.ServeEvent)
	serveEvent.App = app
	serveEvent.Router = pbRouter
	var mux http.Handler
	err = app.OnServe().Trigger(serveEvent, func(e *core.ServeEvent) error {
		var berr error
		mux, berr = e.Router.BuildMux()
		return berr
	})
	if err != nil {
		b.Fatal(err)
	}
	return mux
}
