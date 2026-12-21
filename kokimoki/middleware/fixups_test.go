package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/dop251/goja"
)

func TestNextBypassRoutesCaughtAndUncaught(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				const parts = e.request.url.path.split("/");
				const which = parts[1];
				const caught = parts[2] === "caught";
				try {
					if (which === "requestEvent") {
						e.requestEvent.next();
					} else if (which === "event") {
						e.event.next();
					} else if (which === "eventEvent") {
						e.event.event.next();
					} else if (which === "bodyLimit") {
						$apis.bodyLimit(1024).func(e);
					} else if (which === "requireAuth") {
						e.auth = $app.findFirstRecordByFilter("demo1", "1=1");
						$apis.requireAuth().func(e);
					}
				} catch (err) {
					if (!caught) throw err;
					e.set("caught_error", String(err && err.message ? err.message : err));
				}
			});

			for (const p of ["/requestEvent", "/event", "/eventEvent", "/bodyLimit", "/requireAuth"]) {
				for (const mode of ["caught", "uncaught"]) {
					routerAdd("GET", p + "/" + mode, (e) => {
						__mark();
						return e.json(200, { caught: e.get("caught_error") || null });
					});
				}
			}
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__mark", func() {
				handlerCalls.Add(1)
			})
		},
	})

	// requestEvent is a wrapper-only field and is gone with the real event;
	// caught it just doesn't advance, uncaught the request fails, neither runs
	// the handler inside the Before call.
	cases := []struct {
		path     string
		caught   bool
		wantCode int
		wantMsg  bool
	}{
		{"/requestEvent/uncaught", false, 0, false},
		{"/requestEvent/caught", true, 200, false},
		{"/event/uncaught", false, 500, true},
		{"/event/caught", true, 500, true},
		{"/eventEvent/uncaught", false, 500, true},
		{"/eventEvent/caught", true, 500, true},
		{"/bodyLimit/uncaught", false, 500, true},
		{"/bodyLimit/caught", true, 500, true},
		{"/requireAuth/uncaught", false, 500, true},
		{"/requireAuth/caught", true, 500, true},
	}

	for _, tc := range cases {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, tc.path)
		body := bodyString(t, res)
		after := handlerCalls.Load()

		if tc.caught && tc.wantCode == 200 {
			if res.StatusCode != 200 {
				t.Fatalf("%s: status=%d body=%q", tc.path, res.StatusCode, body)
			}
			if after != before+1 {
				t.Fatalf("%s: handler ran %d times, want 1", tc.path, after-before)
			}
			continue
		}
		if res.StatusCode == 200 {
			t.Fatalf("%s: bypass succeeded: status=%d body=%q", tc.path, res.StatusCode, body)
		}
		if tc.wantCode != 0 && res.StatusCode != tc.wantCode {
			t.Fatalf("%s: status=%d body=%q, want %d", tc.path, res.StatusCode, body, tc.wantCode)
		}
		if tc.wantMsg && !strings.Contains(body, nextNotAllowedMessage) {
			t.Fatalf("%s: body=%q, want %q", tc.path, body, nextNotAllowedMessage)
		}
		if after != before {
			t.Fatalf("%s: route handler ran inside/after bypass attempt", tc.path)
		}
	}
}

func TestDataStoreRejectsRuntimeBoundValues(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/fn") e.set("fn", (x) => x);
				else if (p === "/obj") e.set("obj", { f: (x) => x });
				else if (p === "/arr") e.set("arr", [1, (x) => x]);
				else if (p === "/promise") e.set("promise", Promise.resolve(1));
				else if (p === "/proxy") e.set("proxy", new Proxy({ a: 1 }, {}));
				else e.set("plain", { a: "x", n: 1, ok: true, arr: [false, null], when: new Date() });
			});
			for (const p of ["/fn", "/obj", "/arr", "/promise", "/proxy", "/plain"]) {
				routerAdd("GET", p, (e) => {
					__mark();
					return e.json(200, e.get("plain") || {});
				});
			}
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__mark", func() {
				handlerCalls.Add(1)
			})
		},
	})

	for key, path := range map[string]string{
		"fn":      "/fn",
		"obj":     "/obj",
		"arr":     "/arr",
		"promise": "/promise",
		"proxy":   "/proxy",
	} {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, path)
		body := bodyString(t, res)
		if res.StatusCode != 500 {
			t.Fatalf("%s: status=%d body=%q, want 500", path, res.StatusCode, body)
		}
		var out struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("%s: invalid json %q: %v", path, body, err)
		}
		if !strings.Contains(out.Message, `e.set("`+key+`"`) || !strings.Contains(out.Message, "pass plain data") {
			t.Fatalf("%s: message=%q, want key and plain-data message", path, out.Message)
		}
		if handlerCalls.Load() != before {
			t.Fatalf("%s: route handler ran after rejected e.set value", path)
		}
	}
}

func TestPlainDataSetRaceSafe(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				e.set("plain", {
					s: "value-" + e.request.url.path,
					n: 123,
					b: true,
					arr: ["a", 2, false],
					obj: { nested: "nested-value" },
					when: new Date("2020-01-02T03:04:05Z")
				});
			});
			routerAdd("GET", "/plain", (e) => {
				const v = e.get("plain");
				return e.json(200, {
					s: v.s,
					n: v.n,
					b: v.b,
					arr: v.arr,
					nested: v.obj.nested,
					when: v.when
				});
			});
		`,
	}, envOptions{pool: 2})

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := doReq(t, te.mux, http.MethodGet, "/plain")
			body := bodyString(t, res)
			if res.StatusCode != 200 {
				errs <- "status=" + http.StatusText(res.StatusCode) + " body=" + body
				return
			}
			var out struct {
				S      string `json:"s"`
				N      int    `json:"n"`
				B      bool   `json:"b"`
				Nested string `json:"nested"`
			}
			if err := json.Unmarshal([]byte(body), &out); err != nil {
				errs <- "json: " + err.Error() + " body=" + body
				return
			}
			if !strings.HasPrefix(out.S, "value-") || out.N != 123 || !out.B || out.Nested != "nested-value" {
				errs <- "unexpected body=" + body
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}

func TestDataStoreKeyClearedOnRejection(t *testing.T) {
	t.Parallel()

	var e core.RequestEvent
	snap := snapshotBeforeState(&e)
	e.Set("fn", func(goja.FunctionCall) goja.Value { return nil })
	err := validateBeforeState(&e, snap)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), `e.set("fn"`) {
		t.Fatalf("error=%q", err.Error())
	}
	if e.Get("fn") != nil {
		t.Fatalf("invalid key was not cleared: %#v", e.GetAll())
	}
}

func TestAsyncFunctionRefusedAtRegistration(t *testing.T) {
	t.Parallel()

	var reported atomic.Value
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			try {
				routerUseBefore(async (e) => {
					throw new Error("denied");
				});
				__report("NO_ERROR");
			} catch (err) {
				__report(String(err && err.message ? err.message : err) + "|type=" + (err instanceof TypeError));
			}
			routerAdd("GET", "/after", (e) => e.json(200, { ok: true }));
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__report", func(s string) {
				reported.Store(s)
			})
		},
	})
	_ = te

	got, _ := reported.Load().(string)
	if !strings.Contains(got, "async") || !strings.Contains(got, "type=true") {
		t.Fatalf("registration report=%q, want async TypeError", got)
	}
}

func TestReturnedPromiseOrThenableFails(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/promise") return Promise.resolve(1);
				if (p === "/rejected") return Promise.reject(new Error("secret rejection"));
				if (p === "/thenable") return { then: (resolve) => resolve(1) };
			});
			for (const p of ["/promise", "/rejected", "/thenable"]) {
				routerAdd("GET", p, (e) => {
					__mark();
					return e.json(200, { ok: true });
				});
			}
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__mark", func() {
				handlerCalls.Add(1)
			})
		},
	})

	for _, path := range []string{"/promise", "/rejected", "/thenable"} {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, path)
		body := bodyString(t, res)
		if res.StatusCode != 500 {
			t.Fatalf("%s: status=%d body=%q, want 500", path, res.StatusCode, body)
		}
		if !strings.Contains(body, "Promise/thenable") {
			t.Fatalf("%s: body=%q, want Promise/thenable message", path, body)
		}
		if strings.Contains(body, "secret rejection") {
			t.Fatalf("%s: leaked rejection error: %q", path, body)
		}
		if handlerCalls.Load() != before {
			t.Fatalf("%s: route handler ran after returned promise/thenable", path)
		}
	}
}

func TestRouterUseBeforeRejectedFromHandler(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerAdd("GET", "/try-register", (e) => {
				try {
					routerUseBefore((e2) => {
						e2.set("bad", true);
					});
					return e.json(200, { threw: false });
				} catch (err) {
					return e.json(200, {
						threw: true,
						message: String(err && err.message ? err.message : err)
					});
				}
			});
			routerAdd("GET", "/after", (e) => e.json(200, { bad: e.get("bad") === true }));
		`,
	})

	beforeLen := te.app.OnServe().Length()
	res := doReq(t, te.mux, http.MethodGet, "/try-register")
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"threw":true`) {
		t.Fatalf("try-register status=%d body=%q", res.StatusCode, body)
	}
	if !strings.Contains(body, loaderOnlyMessage) {
		t.Fatalf("try-register body=%q, want %q", body, loaderOnlyMessage)
	}
	if afterLen := te.app.OnServe().Length(); afterLen != beforeLen {
		t.Fatalf("OnServe length changed from %d to %d after rejected call", beforeLen, afterLen)
	}

	res = doReq(t, te.mux, http.MethodGet, "/after")
	body = bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"bad":false`) {
		t.Fatalf("after status=%d body=%q", res.StatusCode, body)
	}
}

func TestAroundRunMustInvokeRun(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				e.set("ran", true);
			});
			routerAdd("GET", "/ok", (e) => {
				__mark();
				return e.json(200, { ran: e.get("ran") });
			});
		`,
	}, envOptions{
		configure: func(c *Config) {
			c.AroundRun = func(vm *goja.Runtime, run func() error) error {
				return nil // does not invoke run
			}
		},
		init: func(vm *goja.Runtime) {
			vm.Set("__mark", func() {
				handlerCalls.Add(1)
			})
		},
	})

	res := doReq(t, te.mux, http.MethodGet, "/ok")
	body := bodyString(t, res)
	if res.StatusCode != 500 {
		t.Fatalf("status=%d body=%q, want 500", res.StatusCode, body)
	}
	if handlerCalls.Load() != 0 {
		t.Fatalf("route handler ran even though AroundRun skipped run")
	}
}

func TestAroundRunForeignErrorHidden(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	const secret = "SECRET_HOST_DEADLINE_ERROR"
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				e.set("ran", true);
			});
			routerAdd("GET", "/ok", (e) => {
				__mark();
				return e.json(200, { ran: e.get("ran") });
			});
		`,
	}, envOptions{
		configure: func(c *Config) {
			c.AroundRun = func(vm *goja.Runtime, run func() error) error {
				_ = run()
				return &httpError{msg: secret}
			}
		},
		init: func(vm *goja.Runtime) {
			vm.Set("__mark", func() {
				handlerCalls.Add(1)
			})
		},
	})

	res := doReq(t, te.mux, http.MethodGet, "/ok")
	body := bodyString(t, res)
	if res.StatusCode != 500 {
		t.Fatalf("status=%d body=%q, want 500", res.StatusCode, body)
	}
	if strings.Contains(body, secret) {
		t.Fatalf("foreign AroundRun error leaked to client: %q", body)
	}
	if !strings.Contains(body, "Something went wrong") {
		t.Fatalf("body=%q, want generic message", body)
	}
	if handlerCalls.Load() != 0 {
		t.Fatalf("route handler ran after foreign AroundRun error")
	}
}

type httpError struct{ msg string }

func (e *httpError) Error() string { return e.msg }

func TestTimeoutInterruptReturns503(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				if (e.request.url.path === "/loop") {
					while (true) {}
				}
				e.set("ok", true);
			});
			routerAdd("GET", "/ok", (e) => e.json(200, { ok: e.get("ok") }));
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

func TestPanicInsideBeforeKeepsPoolClean(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				if (e.request.url.path === "/panic") {
					__boom();
				}
				e.set("ok", true);
			});
			routerAdd("GET", "/ok", (e) => e.json(200, { ok: e.get("ok") }));
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__boom", func() {
				panic("boom")
			})
		},
	})

	res := doReq(t, te.mux, http.MethodGet, "/panic")
	body := bodyString(t, res)
	if res.StatusCode != 500 {
		t.Fatalf("panic status=%d body=%q, want 500", res.StatusCode, body)
	}
	if !strings.Contains(body, "Something went wrong") || strings.Contains(body, "boom") {
		t.Fatalf("panic body=%q, want generic 500 message without detail", body)
	}

	res = doReq(t, te.mux, http.MethodGet, "/ok")
	body = bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("ok after panic status=%d body=%q", res.StatusCode, body)
	}
	if got := te.runtimeCount.Load(); got != 2 {
		t.Fatalf("runtime count=%d after panic, want 2 (pooled runtime still reusable)", got)
	}
}

func TestBeforeWithExhaustedPoolUsesOneOffRuntime(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				e.set("ok", true);
			});
		`,
	}, envOptions{
		setup: func(app core.App) {
			app.OnServe().BindFunc(func(e *core.ServeEvent) error {
				e.Router.GET("/go", func(re *core.RequestEvent) error {
					ok, _ := re.Get("ok").(bool)
					if !ok {
						return re.String(500, "missing ok")
					}
					return re.String(200, "go-ok")
				})
				return e.Next()
			})
		},
	})

	baseline := te.runtimeCount.Load()
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- te.run(func(vm *goja.Runtime) error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	res := doReq(t, te.mux, http.MethodGet, "/go")
	body := bodyString(t, res)
	if res.StatusCode != 200 || body != "go-ok" {
		close(release)
		t.Fatalf("status=%d body=%q", res.StatusCode, body)
	}
	if got := te.runtimeCount.Load(); got != baseline+1 {
		close(release)
		t.Fatalf("runtime count=%d, want %d for one-off runtime", got, baseline+1)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// The one-off runtime is discarded and the pooled runtime is used again.
	res = doReq(t, te.mux, http.MethodGet, "/go")
	body = bodyString(t, res)
	if res.StatusCode != 200 || body != "go-ok" {
		t.Fatalf("second status=%d body=%q", res.StatusCode, body)
	}
	if got := te.runtimeCount.Load(); got != baseline+1 {
		t.Fatalf("runtime count=%d after reuse, want %d", got, baseline+1)
	}
}

func TestRequestContextCancellationInterruptsBefore(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	var startedOnce sync.Once
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				if (e.request.url.path === "/cancel") {
					__started();
					while (true) {}
				}
				e.set("ok", true);
			});
			routerAdd("GET", "/ok", (e) => e.json(200, { ok: e.get("ok") }));
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__started", func() {
				startedOnce.Do(func() { close(started) })
			})
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/cancel", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() {
		te.mux.ServeHTTP(rec, req)
		close(finished)
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for Before function to start")
	}
	cancel()

	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not finish after context cancellation")
	}

	body := rec.Body.String()
	if rec.Code != 503 || !strings.Contains(body, "timed out") {
		t.Fatalf("cancel status=%d body=%q, want 503 timed out", rec.Code, body)
	}

	res := doReq(t, te.mux, http.MethodGet, "/ok")
	body = bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("ok after cancel status=%d body=%q", res.StatusCode, body)
	}
	if got := te.runtimeCount.Load(); got != 2 {
		t.Fatalf("runtime count=%d after cancel, want 2", got)
	}
}

func TestDownstreamErrorNotDropped(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				e.set("before", true);
			});
			routerAdd("GET", "/denied", (e) => {
				throw new ForbiddenError("downstream denied");
			});
		`,
	})

	res := doReq(t, te.mux, http.MethodGet, "/denied")
	body := bodyString(t, res)
	if res.StatusCode != 403 || !strings.Contains(strings.ToLower(body), "downstream denied") {
		t.Fatalf("status=%d body=%q, want 403 downstream error", res.StatusCode, body)
	}
}
