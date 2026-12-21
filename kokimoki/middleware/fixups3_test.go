package middleware

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dop251/goja"
)

type fixupHolder struct {
	Field any
	Map   map[string]any
}

func TestPreExistingContainersMutatedInPlaceRejected(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUse((e) => {
				const p = e.request.url.path;
				if (p === "/premap") {
					e.set("premap", {});
				} else if (p === "/prenested") {
					e.set("prenested", { a: { b: {} } });
				} else if (p === "/prestructfield" || p === "/prestructmap") {
					e.set("prestruct", __newHolder());
				} else if (p === "/prerec") {
					const r = new Record($app.findCollectionByNameOrId("demo1"));
					r.set("meta", {});
					e.set("prerec", r);
				} else if (p === "/preauthmeta") {
					const r = $app.findFirstRecordByFilter("demo1", "1=1");
					r.set("meta", {});
					e.auth = r;
				} else if (p === "/preextra") {
					e.event.extra = { pre: {} };
				} else if (p === "/preboundmap") {
					e.set("preboundmap", { helper: () => "hi" });
				}
				return e.next();
			});
			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/premap") {
					e.get("premap").fn = () => 1;
				} else if (p === "/prenested") {
					e.get("prenested").a.b.fn = () => 1;
				} else if (p === "/prestructfield") {
					e.get("prestruct").field = () => 1;
				} else if (p === "/prestructmap") {
					e.get("prestruct").map.fn = () => 1;
				} else if (p === "/prerec") {
					e.get("prerec").set("helper", () => 1);
				} else if (p === "/preauthmeta") {
					e.auth.get("meta").fn = () => 1;
				} else if (p === "/preextra") {
					e.event.extra.pre.fn = () => 1;
				}
				e.set("after", true);
			});
			for (const p of ["/premap", "/prenested", "/prestructfield", "/prestructmap",
				"/prerec", "/preauthmeta", "/preextra", "/preboundmap"]) {
				routerAdd("GET", p, (e) => {
					__mark();
					return e.json(200, { after: e.get("after") });
				});
			}
		`,
	}, envOptions{
		init: func(vm *goja.Runtime) {
			vm.Set("__mark", func() {
				handlerCalls.Add(1)
			})
			vm.Set("__newHolder", func() *fixupHolder {
				return &fixupHolder{Map: map[string]any{}}
			})
		},
	})

	for _, path := range []string{"/premap", "/prenested", "/prestructfield", "/prestructmap",
		"/prerec", "/preauthmeta", "/preextra"} {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, path)
		body := bodyString(t, res)
		if res.StatusCode != 500 {
			t.Fatalf("%s: status=%d body=%q, want 500", path, res.StatusCode, body)
		}
		msg := apiMessage(t, body)
		if !strings.Contains(msg, "pass plain data") {
			t.Fatalf("%s: message=%q, want plain-data message", path, msg)
		}
		if handlerCalls.Load() != before {
			t.Fatalf("%s: handler ran after in-place mutation was rejected", path)
		}
	}

	before := handlerCalls.Load()
	res := doReq(t, te.mux, http.MethodGet, "/preboundmap")
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("/preboundmap: status=%d body=%q, want 200", res.StatusCode, body)
	}
	if handlerCalls.Load() != before+1 {
		t.Fatal("/preboundmap: handler did not run")
	}
}

func TestRecordExpandRuntimeBoundValuesRejected(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUse((e) => {
				const p = e.request.url.path;
				if (p === "/auth-expand-pre") {
					const r = $app.findFirstRecordByFilter("demo1", "1=1");
					r.setExpand({ pre: {} });
					e.auth = r;
				} else if (p === "/rec-expand-pre") {
					const r = new Record($app.findCollectionByNameOrId("demo1"));
					r.setExpand({ pre: {} });
					e.set("rec", r);
				}
				return e.next();
			});
			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/auth-expand") {
					e.auth = $app.findFirstRecordByFilter("demo1", "1=1");
					e.auth.setExpand({ x: () => 1 });
				} else if (p === "/rec-expand") {
					const r = new Record($app.findCollectionByNameOrId("demo1"));
					r.setExpand({ x: () => 1 });
					e.set("rec", r);
				} else if (p === "/auth-expand-pre") {
					e.auth.setExpand({ pre: { fn: () => 1 } });
				} else if (p === "/rec-expand-pre") {
					e.get("rec").setExpand({ pre: { fn: () => 1 } });
				}
			});
			for (const p of ["/auth-expand", "/rec-expand", "/auth-expand-pre", "/rec-expand-pre"]) {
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

	for _, tc := range []struct {
		path string
		want string
	}{
		{"/auth-expand", "e.auth"},
		{"/rec-expand", "e.set(\"rec\""},
		{"/auth-expand-pre", "e.auth"},
		{"/rec-expand-pre", "e.set(\"rec\""},
	} {
		before := handlerCalls.Load()
		res := doReq(t, te.mux, http.MethodGet, tc.path)
		body := bodyString(t, res)
		if res.StatusCode != 500 {
			t.Fatalf("%s: status=%d body=%q, want 500", tc.path, res.StatusCode, body)
		}
		msg := apiMessage(t, body)
		if !strings.Contains(msg, tc.want) || !strings.Contains(msg, "pass plain data") {
			t.Fatalf("%s: message=%q, want %q and plain-data message", tc.path, msg, tc.want)
		}
		if handlerCalls.Load() != before {
			t.Fatalf("%s: handler ran after expand rejection", tc.path)
		}
	}
}

func TestReturningEventIsNotIterator(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/return-e") {
					return e;
				}
				if (p === "/plain-next") {
					return { next: () => ({ done: true }) };
				}
				e.set("ok", true);
			});
			for (const p of ["/return-e", "/plain-next"]) {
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

	for _, path := range []string{"/return-e", "/plain-next"} {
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
}

func TestDeeplyNestedValueFailsClosed(t *testing.T) {
	t.Parallel()

	var handlerCalls atomic.Int64
	te := newTestEnv(t, map[string]string{
		"main.pb.js": `
			routerUseBefore((e) => {
				const p = e.request.url.path;
				if (p === "/deep") {
					let root = {};
					let cur = root;
					for (let i = 0; i < 100; i++) {
						cur.next = {};
						cur = cur.next;
					}
					e.set("deep", root);
				} else if (p === "/shallow") {
					let root = {};
					let cur = root;
					for (let i = 0; i < 5; i++) {
						cur.next = {};
						cur = cur.next;
					}
					e.set("shallow", root);
				}
			});
			for (const p of ["/deep", "/shallow"]) {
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

	before := handlerCalls.Load()
	res := doReq(t, te.mux, http.MethodGet, "/deep")
	body := bodyString(t, res)
	if res.StatusCode != 500 {
		t.Fatalf("deep: status=%d body=%q, want 500", res.StatusCode, body)
	}
	msg := apiMessage(t, body)
	if !strings.Contains(msg, "too deeply nested to verify") || !strings.Contains(msg, "pass plain data") {
		t.Fatalf("deep: message=%q, want depth rejection", msg)
	}
	if handlerCalls.Load() != before {
		t.Fatal("deep: handler ran after depth rejection")
	}

	before = handlerCalls.Load()
	res = doReq(t, te.mux, http.MethodGet, "/shallow")
	body = bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("shallow: status=%d body=%q, want 200", res.StatusCode, body)
	}
	if handlerCalls.Load() != before+1 {
		t.Fatal("shallow: handler did not run")
	}
}
