package middleware

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/jsvm"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"github.com/dop251/goja"
)

type testEnv struct {
	app          *tests.TestApp
	mw           *Middleware
	mux          http.Handler
	run          func(func(*goja.Runtime) error) error
	runtimeCount *atomic.Int64
	poolVM       *goja.Runtime
}

type envOptions struct {
	pool        int
	hooks       map[string]string
	configure   func(*Config)
	init        func(vm *goja.Runtime)
	setup       func(app core.App)
	onExecutors func(run func(func(*goja.Runtime) error) error)
}

func newTestEnv(t *testing.T, hooks map[string]string, opts ...envOptions) *testEnv {
	t.Helper()

	var o envOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.pool == 0 {
		o.pool = 1
	}

	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	cfg := Config{}
	if o.configure != nil {
		o.configure(&cfg)
	}
	mw := New(app, cfg)

	runtimeCount := &atomic.Int64{}
	var mu sync.Mutex
	var poolVM *goja.Runtime
	onInit := func(vm *goja.Runtime) {
		n := runtimeCount.Add(1)
		if n == 1 {
			mu.Lock()
			poolVM = vm
			mu.Unlock()
		}
		mw.OnInit(vm)
		if o.init != nil {
			o.init(vm)
		}
	}

	var capturedRun func(func(*goja.Runtime) error) error
	hooksDir := t.TempDir()
	for name, content := range hooks {
		if err := os.WriteFile(filepath.Join(hooksDir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if len(hooks) == 0 {
		if err := os.WriteFile(filepath.Join(hooksDir, "test.pb.js"), []byte("// test\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	if err := jsvm.Register(app, jsvm.Config{
		HooksDir:         hooksDir,
		MigrationsDir:    t.TempDir(),
		TypesDir:         t.TempDir(),
		HooksPoolSize:    o.pool,
		HooksPoolMaxSize: o.pool,
		OnInit:           onInit,
		OnExecutors: func(run func(func(*goja.Runtime) error) error) {
			mw.OnExecutors(run)
			capturedRun = run
			if o.onExecutors != nil {
				o.onExecutors(run)
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	if o.setup != nil {
		o.setup(app)
	}

	mux := buildMux(t, app)
	mu.Lock()
	pvm := poolVM
	mu.Unlock()
	return &testEnv{
		app:          app,
		mw:           mw,
		mux:          mux,
		run:          capturedRun,
		runtimeCount: runtimeCount,
		poolVM:       pvm,
	}
}

func buildMux(t *testing.T, app core.App) http.Handler {
	t.Helper()
	pbRouter, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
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
		t.Fatalf("OnServe: %v", err)
	}
	return mux
}

func doReq(t *testing.T, mux http.Handler, method, target string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Result()
}

func bodyString(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBeforeRunsAndSetVisibleToHandler(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				e.set("before_string", "hello");
				e.set("before_number", 42);
				e.set("before_bool", true);
				e.set("before_data", { nested: [1, "a"] });
			});

			routerAdd("GET", "/hello", (e) => {
				return e.json(200, {
					value: e.get("before_string"),
					number: e.get("before_number"),
					flag: e.get("before_bool"),
					data: e.get("before_data"),
				});
			});
		`,
	})

	res := doReq(t, te.mux, http.MethodGet, "/hello")
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status=%d body=%q", res.StatusCode, body)
	}

	var out struct {
		Value  string         `json:"value"`
		Number int64          `json:"number"`
		Flag   bool           `json:"flag"`
		Data   map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("invalid json %q: %v", body, err)
	}
	if out.Value != "hello" || out.Number != 42 || !out.Flag {
		t.Fatalf("unexpected values: %+v", out)
	}
	if len(out.Data) != 1 || out.Data["nested"] == nil {
		t.Fatalf("unexpected data value: %+v", out.Data)
	}
}

func TestBeforeAndRouterUseRegistrationOrder(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				e.set("order", (e.get("order") || "") + "b1,");
			});
			routerUse((e) => {
				e.set("order", (e.get("order") || "") + "m1,");
				return e.next();
			});
			routerUseBefore((e) => {
				e.set("order", (e.get("order") || "") + "b2,");
			}, (e) => {
				e.set("order", (e.get("order") || "") + "b3,");
			});
			routerAdd("GET", "/order", (e) => {
				return e.json(200, { order: (e.get("order") || "") + "handler" });
			});
		`,
	})

	res := doReq(t, te.mux, http.MethodGet, "/order")
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status=%d body=%q", res.StatusCode, body)
	}
	var out struct {
		Order string `json:"order"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("invalid json %q: %v", body, err)
	}
	if out.Order != "b1,m1,b2,b3,handler" {
		t.Fatalf("order=%q, want %q", out.Order, "b1,m1,b2,b3,handler")
	}
}

func TestBeforeAbortByThrowOrWritesResponse(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				const path = e.request.url.path;
				if (path === "/forbidden") {
					throw new ForbiddenError("nope");
				}
				if (path === "/json") {
					return e.json(403, { error: "written" });
				}
				if (path === "/redirect") {
					return e.redirect(302, "/elsewhere");
				}
				e.set("passed", true);
			});

			routerAdd("GET", "/forbidden", (e) => {
				__mark("handler");
				return e.json(200, { ok: true });
			});
			routerAdd("GET", "/json", (e) => {
				__mark("handler");
				return e.json(200, { ok: true });
			});
			routerAdd("GET", "/redirect", (e) => {
				__mark("handler");
				return e.json(200, { ok: true });
			});
			routerAdd("GET", "/ok", (e) => {
				return e.json(200, { passed: e.get("passed") });
			});
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__mark", func(name string) {
				if name == "handler" {
					handlerCalls.Add(1)
				}
			})
		},
	})

	res := doReq(t, te.mux, http.MethodGet, "/forbidden")
	body := bodyString(t, res)
	if res.StatusCode != 403 {
		t.Fatalf("forbidden status=%d body=%q", res.StatusCode, body)
	}
	if !strings.Contains(strings.ToLower(body), "nope") {
		t.Fatalf("forbidden body=%q", body)
	}

	res = doReq(t, te.mux, http.MethodGet, "/json")
	body = bodyString(t, res)
	if res.StatusCode != 403 || !strings.Contains(body, "written") {
		t.Fatalf("json status=%d body=%q", res.StatusCode, body)
	}

	res = doReq(t, te.mux, http.MethodGet, "/redirect")
	bodyString(t, res)
	if res.StatusCode != 302 || res.Header.Get("Location") != "/elsewhere" {
		t.Fatalf("redirect status=%d location=%q", res.StatusCode, res.Header.Get("Location"))
	}

	if got := handlerCalls.Load(); got != 0 {
		t.Fatalf("route handler ran %d times for aborted requests, want 0", got)
	}

	res = doReq(t, te.mux, http.MethodGet, "/ok")
	body = bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"passed":true`) {
		t.Fatalf("ok status=%d body=%q", res.StatusCode, body)
	}
}

func TestBeforeCallingNextThrowsAndDoesNotDoubleHandle(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				if (e.request.url.path === "/uncaught") {
					return e.next();
				}
				try {
					e.next();
					e.set("next_error", "did not throw");
				} catch (err) {
					e.set("next_error", String(err && err.message ? err.message : err));
				}
			});

			routerAdd("GET", "/uncaught", (e) => {
				__mark();
				return e.json(200, { ok: true });
			});
			routerAdd("GET", "/caught", (e) => {
				__mark();
				return e.json(200, { error: e.get("next_error") });
			});
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__mark", func() {
				handlerCalls.Add(1)
			})
		},
	})

	res := doReq(t, te.mux, http.MethodGet, "/uncaught")
	body := bodyString(t, res)
	if res.StatusCode != 500 {
		t.Fatalf("uncaught status=%d body=%q", res.StatusCode, body)
	}
	if !strings.Contains(body, nextNotAllowedMessage) {
		t.Fatalf("uncaught body=%q, want message %q", body, nextNotAllowedMessage)
	}
	if got := handlerCalls.Load(); got != 0 {
		t.Fatalf("handler ran %d times for uncaught next, want 0", got)
	}

	// Even when JS catches the error, the recorded violation fails the
	// request and the chain does not advance.
	res = doReq(t, te.mux, http.MethodGet, "/caught")
	body = bodyString(t, res)
	if res.StatusCode != 500 {
		t.Fatalf("caught status=%d body=%q", res.StatusCode, body)
	}
	if !strings.Contains(body, nextNotAllowedMessage) {
		t.Fatalf("caught body=%q, want message %q", body, nextNotAllowedMessage)
	}
	if got := handlerCalls.Load(); got != 0 {
		t.Fatalf("handler ran %d times after caught next, want 0", got)
	}
}

// TestBeforeReleasesRuntimeDuringDownstreamHandler is the point of the
// package: with a pool of one runtime, the runtime is free while a slow
// downstream handler is still running, and a second call reuses that same
// pooled runtime without creating another one.
func TestBeforeReleasesRuntimeDuringDownstreamHandler(t *testing.T) {
	t.Parallel()

	testReleasePool(t, `
		routerUseBefore((e) => {
			e.set("checked", true);
		});
	`, true)
}

// Contrast: upstream routerUse calls e.next() inside the JS call, so the
// runtime stays busy for the whole downstream handler and the second call
// cannot reuse the pooled runtime.
func TestRouterUseHoldsRuntimeContrast(t *testing.T) {
	t.Parallel()

	testReleasePool(t, `
		routerUse((e) => {
			e.set("checked", true);
			return e.next();
		});
	`, false)
}

func testReleasePool(t *testing.T, hooks string, expectPooled bool) {
	t.Helper()

	entered := make(chan bool, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSlow := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseSlow)

	te := newTestEnv(t, map[string]string{"main.pb.js": hooks}, envOptions{
		setup: func(app core.App) {
			app.OnServe().BindFunc(func(e *core.ServeEvent) error {
				e.Router.GET("/slow", func(re *core.RequestEvent) error {
					checked, _ := re.Get("checked").(bool)
					entered <- checked
					<-release
					return re.String(200, "slow done")
				})
				return e.Next()
			})
		},
	})

	baseline := te.runtimeCount.Load()
	if baseline != 2 {
		t.Fatalf("baseline runtime count=%d, want 2 (1 pooled + loader)", baseline)
	}

	slowDone := make(chan *http.Response, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/slow", nil)
		rec := httptest.NewRecorder()
		te.mux.ServeHTTP(rec, req)
		slowDone <- rec.Result()
	}()

	select {
	case checked := <-entered:
		if !checked {
			t.Fatal("Before/routerUse function did not run before the Go handler")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the slow Go handler")
	}

	// While the downstream Go handler is blocked, make a second call on the
	// hook executor pool. It must complete immediately.
	type secondResult struct {
		vm  *goja.Runtime
		err error
	}
	second := make(chan secondResult, 1)
	go func() {
		var got *goja.Runtime
		err := te.run(func(vm *goja.Runtime) error {
			got = vm
			_, err := vm.RunString("1 + 1")
			return err
		})
		second <- secondResult{vm: got, err: err}
	}()

	var res secondResult
	select {
	case res = <-second:
	case <-time.After(3 * time.Second):
		releaseSlow()
		t.Fatal("second hook call did not return while downstream handler was blocked")
	}
	if res.err != nil {
		releaseSlow()
		t.Fatalf("second hook call error: %v", res.err)
	}

	after := te.runtimeCount.Load()
	if expectPooled {
		if res.vm != te.poolVM {
			releaseSlow()
			t.Fatalf("second call did not reuse the pooled runtime")
		}
		if after != baseline {
			releaseSlow()
			t.Fatalf("runtime factory calls grew from %d to %d while pooled runtime was free", baseline, after)
		}
	} else {
		if res.vm == te.poolVM {
			releaseSlow()
			t.Fatal("routerUse unexpectedly released the pooled runtime during e.next()")
		}
		if after != baseline+1 {
			releaseSlow()
			t.Fatalf("runtime factory calls=%d, want %d (one-off while pooled runtime was busy)", after, baseline+1)
		}
	}

	releaseSlow()
	select {
	case slowRes := <-slowDone:
		slowBody := bodyString(t, slowRes)
		if slowRes.StatusCode != 200 || slowBody != "slow done" {
			t.Fatalf("slow response status=%d body=%q", slowRes.StatusCode, slowBody)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the slow request to finish")
	}
}

func TestBeforeSeesOnInitBindings(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				if (typeof __marker === "undefined" || __marker !== "ok") {
					throw new Error("missing OnInit binding");
				}
				e.set("marker", __marker);
			});

			routerAdd("GET", "/bind", (e) => {
				return e.json(200, { marker: e.get("marker") });
			});
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__marker", "ok")
		},
	})

	res := doReq(t, te.mux, http.MethodGet, "/bind")
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"marker":"ok"`) {
		t.Fatalf("status=%d body=%q", res.StatusCode, body)
	}
}

func TestBeforeAroundRunCalledAndCanAbort(t *testing.T) {
	t.Parallel()

	var aroundCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				if (e.request.url.path === "/abort") {
					throw new ForbiddenError("should not be reached");
				}
				e.set("ran", true);
			});

			routerAdd("GET", "/ok", (e) => {
				return e.json(200, { ran: e.get("ran") });
			});
			routerAdd("GET", "/abort", (e) => {
				return e.json(200, { ran: e.get("ran") });
			});
		`,
	}, envOptions{
		configure: func(c *Config) {
			c.Timeout = time.Nanosecond // ignored when AroundRun is set
			c.AroundRun = func(vm *goja.Runtime, run func() error) error {
				aroundCalls.Add(1)
				return run()
			}
		},
	})

	res := doReq(t, te.mux, http.MethodGet, "/ok")
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"ran":true`) {
		t.Fatalf("ok status=%d body=%q", res.StatusCode, body)
	}
	if aroundCalls.Load() < 1 {
		t.Fatalf("AroundRun was not called")
	}

	// AroundRun aborting by returning its own error stops the chain.
	var abortCalls atomic.Int64
	te2 := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				e.set("ran", true);
			});
			routerAdd("GET", "/ok", (e) => {
				return e.json(200, { ran: e.get("ran") });
			});
		`,
	}, envOptions{
		configure: func(c *Config) {
			c.AroundRun = func(vm *goja.Runtime, run func() error) error {
				abortCalls.Add(1)
				return http.ErrHandlerTimeout
			}
		},
	})
	res = doReq(t, te2.mux, http.MethodGet, "/ok")
	body = bodyString(t, res)
	if res.StatusCode == 200 || strings.Contains(body, `"ran":true`) {
		t.Fatalf("abort status=%d body=%q", res.StatusCode, body)
	}
	if abortCalls.Load() < 1 {
		t.Fatalf("AroundRun abort was not called")
	}
}

func TestBeforeTimeoutInterruptsAndRuntimeStaysClean(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				if (e.request.url.path === "/loop") {
					while (true) {}
				}
				e.set("ok", true);
			});

			routerAdd("GET", "/ok", (e) => {
				return e.json(200, { ok: e.get("ok") });
			});
		`,
	}, envOptions{
		configure: func(c *Config) {
			c.Timeout = 30 * time.Millisecond
		},
	})

	res := doReq(t, te.mux, http.MethodGet, "/loop")
	body := bodyString(t, res)
	if res.StatusCode != 503 || !strings.Contains(body, "timed out") {
		t.Fatalf("loop status=%d body=%q, want 503 timed out", res.StatusCode, body)
	}

	res = doReq(t, te.mux, http.MethodGet, "/ok")
	body = bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("ok after timeout status=%d body=%q", res.StatusCode, body)
	}
	if got := te.runtimeCount.Load(); got != 2 {
		t.Fatalf("runtime count=%d after timeout, want 2", got)
	}
}
