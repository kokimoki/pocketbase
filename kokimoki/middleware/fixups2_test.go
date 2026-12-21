package middleware

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/dop251/goja"
)

func TestExtraRuntimeBoundValuesRejected(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUse((e) => {
				if (e.request.url.path === "/extra-preexisting") {
					e.event.extra = { helper: () => "hi" };
				}
				return e.next();
			});
			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/extra") {
					e.event.extra = { helper: () => "hi" };
				} else if (p === "/extra-newkey") {
					if (!e.event.extra) e.event.extra = {};
					e.event.extra.helper = () => "hi";
				} else if (p === "/extra-preexisting") {
					e.set("ok", true);
				}
			});
			for (const p of ["/extra", "/extra-newkey", "/extra-preexisting"]) {
				routerAdd("GET", p, (e) => {
					__mark();
					return e.json(200, { ok: e.get("ok") === true });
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

	for _, path := range []string{"/extra", "/extra-newkey"} {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, path)
		body := bodyString(t, res)
		if res.StatusCode != 500 {
			t.Fatalf("%s: status=%d body=%q, want 500", path, res.StatusCode, body)
		}
		msg := apiMessage(t, body)
		if !strings.Contains(msg, `e.event.extra["helper"]`) || !strings.Contains(msg, "pass plain data") {
			t.Fatalf("%s: message=%q, want extra key and plain-data message", path, msg)
		}
		if handlerCalls.Load() != before {
			t.Fatalf("%s: route handler ran after rejected Extra value", path)
		}
	}

	res := doReq(t, te.mux, http.MethodGet, "/extra-preexisting")
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("preexisting extra status=%d body=%q", res.StatusCode, body)
	}

	// Direct unit check that the invalid Extra entry is deleted.
	var ev core.RequestEvent
	snap := snapshotBeforeState(&ev)
	ev.Extra = map[string]any{"helper": func() {}}
	if err := validateBeforeState(&ev, snap); err == nil {
		t.Fatal("expected Extra validation error")
	}
	if _, ok := ev.Extra["helper"]; ok {
		t.Fatalf("invalid Extra key still present: %#v", ev.Extra)
	}
}

func TestRecordRuntimeBoundValuesRejected(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUse((e) => {
				if (e.request.url.path === "/authmutate") {
					e.auth = $app.findFirstRecordByFilter("demo1", "1=1");
				}
				return e.next();
			});
			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/recstore") {
					const r = new Record($app.findCollectionByNameOrId("demo1"));
					r.set("helper", () => "hi");
					e.set("rec", r);
				} else if (p === "/authnew") {
					const r = $app.findFirstRecordByFilter("demo1", "1=1");
					r.set("helper", () => "hi");
					e.auth = r;
				} else if (p === "/authmutate") {
					e.auth.set("helper", () => "hi");
				} else if (p === "/plainrec") {
					const r = new Record($app.findCollectionByNameOrId("demo1"));
					r.set("helper", "plain");
					e.set("rec", r);
					e.auth = r;
				}
			});
			for (const p of ["/recstore", "/authnew", "/authmutate", "/plainrec"]) {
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

	cases := []struct {
		path     string
		wantCode int
		wantMsg  string
	}{
		{"/recstore", 500, `e.set("rec"`},
		{"/authnew", 500, "e.auth"},
		{"/authmutate", 500, "e.auth"},
		{"/plainrec", 200, ""},
	}
	for _, tc := range cases {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, tc.path)
		body := bodyString(t, res)
		if res.StatusCode != tc.wantCode {
			t.Fatalf("%s: status=%d body=%q, want %d", tc.path, res.StatusCode, body, tc.wantCode)
		}
		if tc.wantMsg != "" {
			msg := apiMessage(t, body)
			if !strings.Contains(msg, tc.wantMsg) || !strings.Contains(msg, "pass plain data") {
				t.Fatalf("%s: message=%q, want %q and plain-data message", tc.path, msg, tc.wantMsg)
			}
			if !strings.Contains(msg, "helper") {
				t.Fatalf("%s: message=%q, want record field name", tc.path, msg)
			}
			if handlerCalls.Load() != before {
				t.Fatalf("%s: handler ran after rejected record", tc.path)
			}
		} else if handlerCalls.Load() != before+1 {
			t.Fatalf("%s: handler did not run for plain record", tc.path)
		}
	}
}

func TestAnyFuncAndStructWithFuncRejected(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				if (e.request.url.path === "/cmd") {
					e.set("cmd", new Command({ run: () => {} }));
				}
			});
			routerAdd("GET", "/cmd", (e) => {
				__mark();
				return e.json(200, { ok: true });
			});
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__mark", func() {
				handlerCalls.Add(1)
			})
		},
	})

	res := doReq(t, te.mux, http.MethodGet, "/cmd")
	body := bodyString(t, res)
	if res.StatusCode != 500 {
		t.Fatalf("cmd status=%d body=%q, want 500", res.StatusCode, body)
	}
	if msg := apiMessage(t, body); !strings.Contains(msg, `e.set("cmd"`) || !strings.Contains(msg, "pass plain data") {
		t.Fatalf("cmd message=%q, want key and plain-data message", msg)
	}
	if handlerCalls.Load() != 0 {
		t.Fatal("handler ran after rejected Command value")
	}

	// Direct checks: any func signature, struct holding a func, and a pointer
	// to a goja package type are all rejected.
	type holder struct {
		Fn func(int) int
	}
	values := []any{
		func(int) int { return 1 },
		holder{Fn: func(int) int { return 1 }},
		&holder{Fn: func(int) int { return 1 }},
		new(goja.Object),
	}
	for i, val := range values {
		var ev core.RequestEvent
		snap := snapshotBeforeState(&ev)
		ev.Set("bad", val)
		err := validateBeforeState(&ev, snap)
		if err == nil {
			t.Fatalf("case %d (%T): expected validation error", i, val)
		}
		if ev.Get("bad") != nil {
			t.Fatalf("case %d (%T): invalid value was not cleared", i, val)
		}
	}
}

func TestPreExistingBoundValuesAllowedOnlyIfUnchanged(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUse((e) => {
				e.set("helper", () => "hi");
				if (e.request.url.path === "/preextra") {
					e.event.extra = { helper: () => "hi" };
				}
				if (e.request.url.path === "/preauth") {
					const r = $app.findFirstRecordByFilter("demo1", "1=1");
					r.set("helper", () => "hi");
					e.auth = r;
				}
				return e.next();
			});
			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/prereplace") {
					e.set("helper", __goHelper);
				}
				e.set("before", true);
			});
			for (const p of ["/prestore", "/preextra", "/preauth", "/prereplace"]) {
				routerAdd("GET", p, (e) => {
					__mark();
					return e.json(200, { before: e.get("before") });
				});
			}
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__mark", func() {
				handlerCalls.Add(1)
			})
			vm.Set("__goHelper", func(s string) string { return s })
		},
	})

	for _, path := range []string{"/prestore", "/preextra", "/preauth"} {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, path)
		body := bodyString(t, res)
		if res.StatusCode != 200 || !strings.Contains(body, `"before":true`) {
			t.Fatalf("%s: status=%d body=%q, want 200", path, res.StatusCode, body)
		}
		if handlerCalls.Load() != before+1 {
			t.Fatalf("%s: handler did not run", path)
		}
	}

	before := handlerCalls.Load()
	res := doReq(t, te.mux, http.MethodGet, "/prereplace")
	body := bodyString(t, res)
	if res.StatusCode != 500 || !strings.Contains(apiMessage(t, body), `e.set("helper"`) {
		t.Fatalf("prereplace status=%d body=%q, want 500", res.StatusCode, body)
	}
	if handlerCalls.Load() != before {
		t.Fatal("handler ran after rejected replacement value")
	}
}

func apiMessage(t *testing.T, body string) string {
	t.Helper()
	var out struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("invalid error json %q: %v", body, err)
	}
	return out.Message
}

func TestGeneratorRefusedAtRegistrationAndRuntime(t *testing.T) {
	t.Parallel()

	var reported atomic.Value
	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			try {
				routerUseBefore(function* (e) {
					throw new ForbiddenError("denied");
				});
				__report("NO_ERROR");
			} catch (err) {
				__report(String(err && err.message ? err.message : err) + "|type=" + (err instanceof TypeError));
			}

			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/gen") {
					function* g() { yield 1; }
					return g();
				}
				if (p === "/iter") {
					return [1, 2][Symbol.iterator]();
				}
				function* g() { yield 1; yield 2; }
				let sum = 0;
				for (const v of g()) sum += v;
				e.set("sum", sum);
			});
			for (const p of ["/gen", "/iter", "/ok"]) {
				routerAdd("GET", p, (e) => {
					__mark();
					return e.json(200, { sum: e.get("sum") });
				});
			}
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__report", func(s string) {
				reported.Store(s)
			})
			vm.Set("__mark", func() {
				handlerCalls.Add(1)
			})
		},
	})

	got, _ := reported.Load().(string)
	if !strings.Contains(got, "generator") || !strings.Contains(got, "type=true") {
		t.Fatalf("registration report=%q, want generator TypeError", got)
	}

	for _, path := range []string{"/gen", "/iter"} {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, path)
		body := bodyString(t, res)
		if res.StatusCode != 500 {
			t.Fatalf("%s: status=%d body=%q, want 500", path, res.StatusCode, body)
		}
		if !strings.Contains(body, "iterator/generator") {
			t.Fatalf("%s: body=%q, want iterator/generator message", path, body)
		}
		if handlerCalls.Load() != before {
			t.Fatalf("%s: handler ran after returned generator/iterator", path)
		}
	}

	before := handlerCalls.Load()
	res := doReq(t, te.mux, http.MethodGet, "/ok")
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"sum":3`) {
		t.Fatalf("ok status=%d body=%q, want 200 sum 3", res.StatusCode, body)
	}
	if handlerCalls.Load() != before+1 {
		t.Fatal("handler did not run for sync function using an internal generator")
	}
}

func TestUnreturnedPromiseDoesNotStopRequest(t *testing.T) {
	t.Parallel()

	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				Promise.resolve(1);
				Promise.reject(new Error("ignored"));
				e.set("ok", true);
			});
			routerAdd("GET", "/ok", (e) => e.json(200, { ok: e.get("ok") }));
		`,
	})

	res := doReq(t, te.mux, http.MethodGet, "/ok")
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("status=%d body=%q, want 200", res.StatusCode, body)
	}
	var out struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || !out.OK {
		t.Fatalf("body=%q err=%v", body, err)
	}
}
