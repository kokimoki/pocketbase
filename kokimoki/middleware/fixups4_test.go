package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/dop251/goja"
)

type countingReadCloser struct {
	r     io.Reader
	reads atomic.Int32
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	c.reads.Add(1)
	return c.r.Read(p)
}

func (c *countingReadCloser) Close() error { return nil }

func TestBeforeDoesNotReadRequestBodyWhenRequestInfoNotUsed(t *testing.T) {
	t.Parallel()

	const content = `{"hello":"world"}`
	body := &countingReadCloser{r: strings.NewReader(content)}
	var readsBeforeRoute atomic.Int32
	var gotBody atomic.Value

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				e.set("before", true);
			});
		`,
	}, envOptions{
		setup: func(app core.App) {
			app.OnServe().BindFunc(func(e *core.ServeEvent) error {
				e.Router.POST("/echo", func(re *core.RequestEvent) error {
					readsBeforeRoute.Store(body.reads.Load())
					b, err := io.ReadAll(re.Request.Body)
					if err != nil {
						return err
					}
					gotBody.Store(string(b))
					return re.String(200, "ok")
				})
				return e.Next()
			})
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/echo", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	te.mux.ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status=%d body=%q, want 200", rec.Code, rec.Body.String())
	}
	if got := readsBeforeRoute.Load(); got != 0 {
		t.Fatalf("body was read %d time(s) before the route handler ran, want 0", got)
	}
	if got, _ := gotBody.Load().(string); got != content {
		t.Fatalf("route read body=%q, want %q", got, content)
	}
	if body.reads.Load() == 0 {
		t.Fatal("route did not read from the request body")
	}
}

func TestReturnedPlainIterablesIgnoredButIteratorsRejected(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/array") {
					return [1, 2];
				}
				if (p === "/string") {
					return "hello";
				}
				if (p === "/map") {
					return new Map([["a", 1]]);
				}
				if (p === "/gen") {
					function* g() { yield 1; }
					return g();
				}
				if (p === "/iter") {
					return [1, 2][Symbol.iterator]();
				}
			});
			for (const p of ["/array", "/string", "/map", "/gen", "/iter"]) {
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

	for _, path := range []string{"/array", "/string", "/map"} {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, path)
		body := bodyString(t, res)
		if res.StatusCode != 200 {
			t.Fatalf("%s: status=%d body=%q, want 200", path, res.StatusCode, body)
		}
		if handlerCalls.Load() != before+1 {
			t.Fatalf("%s: handler did not run", path)
		}
	}

	for _, path := range []string{"/gen", "/iter"} {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, path)
		body := bodyString(t, res)
		if res.StatusCode != 500 {
			t.Fatalf("%s: status=%d body=%q, want 500", path, res.StatusCode, body)
		}
		if !strings.Contains(apiMessage(t, body), "iterator/generator") {
			t.Fatalf("%s: body=%q, want iterator/generator message", path, body)
		}
		if handlerCalls.Load() != before {
			t.Fatalf("%s: handler ran after iterator rejection", path)
		}
	}
}
