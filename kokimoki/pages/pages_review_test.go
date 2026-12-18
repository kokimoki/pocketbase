package pages

import (
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"github.com/dop251/goja"
)

func reviewGet(t *testing.T, te *testEnv, target string) (int, string) {
	t.Helper()
	res := te.req(t, http.MethodGet, target, nil, nil)
	return res.StatusCode, bodyString(t, res)
}

func TestReviewH1RuntimeInstanceKeyedByPathAndHash(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"a/index.ts":        `const d = require('./_private/d.json'); module.exports = { get(ctx) { return ctx.res.text('A:' + d.v) } }`,
		"b/index.ts":        `const d = require('./_private/d.json'); module.exports = { get(ctx) { return ctx.res.text('A:' + d.v) } }`,
		"a/_private/d.json": `{"v":"alpha"}`,
		"b/_private/d.json": `{"v":"beta"}`,
		"c/index.ejs":       `<% const d = require('./_private/d.json') %><%= d.v %>`,
		"d/index.ejs":       `<% const d = require('./_private/d.json') %><%= d.v %>`,
		"c/_private/d.json": `{"v":"gamma"}`,
		"d/_private/d.json": `{"v":"delta"}`,
	}, envOptions{pool: 1, dev: true})
	if st, b := reviewGet(t, te, "/a"); st != 200 || b != "A:alpha" {
		t.Fatalf("/a = %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/b"); st != 200 || b != "A:beta" {
		t.Fatalf("/b = %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/c"); st != 200 || b != "gamma" {
		t.Fatalf("/c = %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/d"); st != 200 || b != "delta" {
		t.Fatalf("/d = %d %q", st, b)
	}
}

func TestReviewH2MarkdownEscapedOutputIsNotMarkup(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"index.md": "Hello <%= ctx.req.query('name') %>\n\nSource [bad](javascript:alert(1)) and [ok](https://example.com).\n\n<%- '<b>raw</b>' %>",
	})
	payloads := []string{
		"[click](javascript:alert(1))",
		"![x](https://evil/t.gif)",
		`<script>alert(1)</script>`,
		`"><img src=x onerror=alert(1)>`,
	}
	for _, p := range payloads {
		st, body := reviewGet(t, te, "/?name="+url.QueryEscape(p))
		if st != 200 {
			t.Fatalf("status %d body %q", st, body)
		}
		if strings.Contains(body, `<img`) || strings.Contains(body, `<script>`) ||
			strings.Contains(body, `href="javascript:`) {
			t.Fatalf("payload %q became markup: %q", p, body)
		}
		if !strings.Contains(body, "[click]") && p == payloads[0] {
			t.Fatalf("payload text missing: %q", body)
		}
	}
	st, body := reviewGet(t, te, "/?name=x")
	if st != 200 || !strings.Contains(body, `<a href="https://example.com">ok</a>`) {
		t.Fatalf("safe link missing: %d %q", st, body)
	}
	if strings.Contains(body, `javascript:alert(1)`) && strings.Contains(body, `href="javascript:`) {
		t.Fatalf("dangerous markdown link rendered: %q", body)
	}
	if !strings.Contains(body, "<b>raw</b>") {
		t.Fatalf("raw escape hatch broken: %q", body)
	}
}

func TestReviewH3ServerScriptsAttributesAndUnicode(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"attrs/index.ets": `<script server lang="ts">
const n: number = 41
</script><%= n + 1 %>`,
		"unicode.ejs": "İ\n<SCRIPT SERVER>\nconst m = 7\n</SCRIPT>\n<%= m %>",
	})
	st, body := reviewGet(t, te, "/attrs/")
	if st != 200 || body != "42" {
		t.Fatalf("attrs: %d %q", st, body)
	}
	if strings.Contains(body, "const n") || strings.Contains(body, "<script") {
		t.Fatalf("server block leaked: %q", body)
	}
	st, body = reviewGet(t, te, "/unicode")
	if st != 200 || !strings.Contains(body, "İ") || !strings.Contains(body, "7") {
		t.Fatalf("unicode: %d %q", st, body)
	}
	if strings.Contains(body, "const m") {
		t.Fatalf("server block leaked after unicode: %q", body)
	}
	for _, tc := range []struct {
		name string
		src  string
		line string
	}{
		{"unclosed block", "line1\n<script server lang=\"ts\">\nconst x = 1\n", "line 2"},
		{"unclosed tag", "line1\n<script server lang=\"ts\"\n", "line 2"},
	} {
		_, _, err := newPagesOnly(t, map[string]string{"bad.ejs": tc.src})
		if err == nil {
			t.Fatalf("%s: expected build error", tc.name)
		}
		msg := err.Error()
		if !strings.Contains(msg, "bad.ejs") || !strings.Contains(msg, tc.line) {
			t.Fatalf("%s: error %q missing file/line %s", tc.name, msg, tc.line)
		}
	}
}

func TestReviewL2StaticRulesTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		rel  string
		want bool
	}{
		{"app.css", true},
		{"assets/logo.png", true},
		{".well-known/security.txt", true},
		{".well-known/acme/challenge", true},
		{"secret.TS", false},
		{"page.ETS", false},
		{"tpl.EJS", false},
		{"doc.MD", false},
		{"comp.TSX", false},
		{"comp.JSX", false},
		{"types.d.TS", false},
		{"about.ts.bak", false},
		{"about.ets~", false},
		{"main.js.orig", false},
		{"main.js.swp", false},
		{"package.json", false},
		{"sub/package.json", false},
		{"package-lock.json", false},
		{"sub/package-lock.json", false},
		{"yarn.lock", false},
		{"sub/pnpm-lock.yaml", false},
		{"tsconfig.json", false},
		{"sub/tsconfig.json", false},
		{".well-known/_private/x.txt", false},
		{".well-known/.env", false},
		{".well-known/-draft.txt", false},
		{".well-known/+x.txt", false},
		{".well-known/.hidden/x.txt", false},
		{"_private/x.txt", false},
		{".env", false},
		{"-notes.txt", false},
		{"+file.txt", false},
	}
	for _, tc := range cases {
		if got := isServableStatic(tc.rel); got != tc.want {
			t.Errorf("isServableStatic(%q)=%v, want %v", tc.rel, got, tc.want)
		}
	}
}

func TestReviewL2StaticSourcesNotServed(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"secret.TS":                  `module.exports = { get(ctx) { return ctx.res.text('ts-code') } }`,
		"page.ETS":                   `<%= 1 + 1 %>`,
		"about.ts.bak":               "BAK-SECRET",
		"notes.ets~":                 "TILDE-SECRET",
		"package.json":               `{"secret":"PKG-SECRET"}`,
		"package-lock.json":          `{"secret":"LOCK-SECRET"}`,
		"tsconfig.json":              `{"secret":"TSC-SECRET"}`,
		".well-known/_private/x.txt": "WK-PRIVATE-SECRET",
		".well-known/.env":           "WK-ENV-SECRET",
		".well-known/ok.txt":         "WK-OK",
		"app.css":                    "body{}",
	})
	for _, p := range []string{"/secret.TS", "/page.ETS", "/about.ts.bak", "/notes.ets~", "/package.json", "/package-lock.json", "/tsconfig.json", "/.well-known/_private/x.txt", "/.well-known/.env"} {
		st, body := reviewGet(t, te, p)
		if st == 200 || strings.Contains(body, "SECRET") || strings.Contains(body, "module.exports") {
			t.Fatalf("%s served: %d %q", p, st, body)
		}
	}
	if st, b := reviewGet(t, te, "/.well-known/ok.txt"); st != 200 || b != "WK-OK" {
		t.Fatalf("well-known ok: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/app.css"); st != 200 || b != "body{}" {
		t.Fatalf("css: %d %q", st, b)
	}
}

func TestReviewM8StoreJSONOnly(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"set.ts": `module.exports = { get(ctx) {
			ctx.store('v', { a: { b: 1 }, list: [1, 'x'] })
			return ctx.res.text('set')
		} }`,
		"mutate.ts": `module.exports = { get(ctx) {
			const v = ctx.store('v')
			v.a.b = 99
			const w = ctx.store('v')
			return ctx.res.text(String(w.a.b))
		} }`,
		"fn.ts": `module.exports = { get(ctx) {
			ctx.store('f', { nested: [function () {}] })
			return ctx.res.text('no')
		} }`,
		"cyc.ts": `module.exports = { get(ctx) {
			const a = {}; a.self = a
			ctx.store('c', a)
			return ctx.res.text('no')
		} }`,
	}, envOptions{dev: true})
	if st, b := reviewGet(t, te, "/set"); st != 200 || b != "set" {
		t.Fatalf("set: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/mutate"); st != 200 || b != "1" {
		t.Fatalf("mutate: %d %q", st, b)
	}
	for _, p := range []string{"/fn", "/cyc"} {
		st, b := reviewGet(t, te, p)
		if st != 500 || !strings.Contains(b, "JSON-serialisable") {
			t.Fatalf("%s: %d %q", p, st, b)
		}
	}
}

func TestReviewL14FrontMatterPerRequestAndPrecedence(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"fm.md": `---
title: fm-title
nested:
  x: orig
list:
  - a
  - b
---
<% const n = meta('nested'); const before = n.x; n.x = 'mutated' %><%= before %>|<%= meta('nested').x %>|<%= meta('list').join(',') %>`,
		"code.md": `---
title: fm-title
other: fm-other
---
<%= meta('title') %>|<%= meta('other') %>`,
		"code.ts":     `module.exports = { load(ctx) { ctx.meta('title', 'code-title') } }`,
		"partial.ejs": `<% ctx.meta('title', 'page-title'); ctx.meta('keep', 'yes') %><%- include('part') %>|<%= meta('title') %>|<%= meta('keep') %>|<%= meta('other') === undefined %>`,
		"_private/part.md": `---
title: partial-title
other: partial-other
---
partial-body`,
	})
	if st, b := reviewGet(t, te, "/fm"); st != 200 || !strings.Contains(b, "orig|mutated|a,b") {
		t.Fatalf("fm1: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/fm"); st != 200 || !strings.Contains(b, "orig|mutated|a,b") {
		t.Fatalf("fm2: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/code"); st != 200 || !strings.Contains(b, "code-title|fm-other") {
		t.Fatalf("code precedence: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/partial"); st != 200 || !strings.Contains(b, "page-title|yes|true") {
		t.Fatalf("partial front matter: %d %q", st, b)
	}
}

func TestReviewL15StaleCtxResponseInert(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"state.ts": `let stale = null
module.exports = {
  get(ctx) {
    if (ctx.req.query('save')) { stale = ctx; return ctx.res.text('saved') }
    if (stale) {
      stale.res.status(201).header('X-Bad', '1')
      // Try to overwrite the current response too.
      stale.state = ctx
      stale.res.status(202).header('X-Bad', '2')
    }
    return ctx.res.text('ok')
  }
}`,
	}, envOptions{pool: 1, dev: true})
	if st, b := reviewGet(t, te, "/state?save=1"); st != 200 || b != "saved" {
		t.Fatalf("save: %d %q", st, b)
	}
	res := te.req(t, http.MethodGet, "/state", nil, nil)
	b := bodyString(t, res)
	if res.StatusCode != 500 || res.Header.Get("X-Bad") != "" {
		t.Fatalf("stale ctx not inert: %d %q headers=%v", res.StatusCode, b, res.Header)
	}
	if !strings.Contains(b, "no longer usable") && !strings.Contains(b, "call") {
		t.Fatalf("expected inert-res error, got %q", b)
	}
}

func TestReviewM5ErrorRenderPanicDoesNotLosePooledRuntime(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"bad.ejs":    `<% throw { get message() { throw new Error('x') } } %>`,
		"+error.ejs": `<% throw { get message() { throw new Error('x') } } %>`,
		"ok.ejs":     `ok`,
		"counter.ts": `let n = 0; module.exports = { get(ctx) { n++; return ctx.res.text(String(n)) } }`,
	}, envOptions{pool: 1})
	if st, b := reviewGet(t, te, "/counter"); st != 200 || b != "1" {
		t.Fatalf("counter1: %d %q", st, b)
	}
	st, body := reviewGet(t, te, "/bad")
	if st != 500 || strings.Contains(body, "Error: x") {
		t.Fatalf("bad: %d %q", st, body)
	}
	// Same pooled runtime must still be available and hold its module state.
	if st, b := reviewGet(t, te, "/counter"); st != 200 || b != "2" {
		t.Fatalf("pooled runtime lost after error render panic: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/ok"); st != 200 || b != "ok" {
		t.Fatalf("ok: %d %q", st, b)
	}
	run := te.pages.getRun()
	if err := run(func(vm *goja.Runtime) error {
		_, err := vm.RunString(`1 + 1`)
		return err
	}); err != nil {
		t.Fatalf("runtime not clean: %v", err)
	}
}

func TestReviewL7StatusRangeValidation(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"status42.ts":  `module.exports = { get(ctx) { ctx.res.status(42); return ctx.res.text('x') } }`,
		"json1000.ts":  `module.exports = { get(ctx) { return ctx.res.json(1000, { ok: true }) } }`,
		"caught.ts":    `module.exports = { get(ctx) { try { ctx.res.status(42); return ctx.res.text('bad') } catch (e) { return ctx.res.text('caught:' + e.message) } } }`,
		"httpError.ts": `module.exports = { get(ctx) { throw ctx.httpError(1000, 'bad') } }`,
		"low.ts":       `module.exports = { get(ctx) { return ctx.res.text(99, 'bad') } }`,
	}, envOptions{dev: true})
	for _, p := range []string{"/status42", "/json1000", "/low"} {
		st, b := reviewGet(t, te, p)
		if st != 500 || !strings.Contains(b, "between 100 and 999") {
			t.Fatalf("%s: %d %q", p, st, b)
		}
	}
	if st, b := reviewGet(t, te, "/caught"); st != 200 || !strings.HasPrefix(b, "caught:") {
		t.Fatalf("caught: %d %q", st, b)
	}
	st, b := reviewGet(t, te, "/httpError")
	if st != 500 {
		t.Fatalf("httpError out of range: %d %q", st, b)
	}
}

func TestReviewL6RequestBodyMalformedJSON(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"raw.ts": `module.exports = { post(ctx) { const v = ctx.req.body(); return ctx.res.text('ok') } }`,
		"caught.ts": `module.exports = { post(ctx) {
			try { ctx.req.body(); return ctx.res.text('no') } catch (e) {
				return ctx.res.text(String(e.status) + ':' + e.message)
			}
		} }`,
		"twice.ts": `module.exports = { post(ctx) {
			let a, b
			try { ctx.req.body() } catch (e) { a = e.status + ':' + e.message }
			try { ctx.req.body() } catch (e) { b = e.status + ':' + e.message }
			return ctx.res.text((a === b ? 'same:' : 'diff:') + a)
		} }`,
		"ok.ts": `module.exports = { post(ctx) { const a = ctx.req.body(); const b = ctx.req.body(); return ctx.res.json({ same: a === b, v: a.x }) } }`,
	}, envOptions{dev: true})
	post := func(p, body string) (int, string) {
		res := te.req(t, http.MethodPost, p, strings.NewReader(body), map[string]string{"Content-Type": "application/json"})
		return res.StatusCode, bodyString(t, res)
	}
	st, b := post("/raw", "{bad")
	if st != 400 || !strings.Contains(b, "ctx.req.body()") {
		t.Fatalf("raw: %d %q", st, b)
	}
	st, b = post("/caught", "{bad")
	if st != 200 || !strings.HasPrefix(b, "400:") {
		t.Fatalf("caught: %d %q", st, b)
	}
	st, b = post("/twice", "{bad")
	if st != 200 || !strings.HasPrefix(b, "same:400:") {
		t.Fatalf("twice: %d %q", st, b)
	}
	st, b = post("/ok", `{"x":7}`)
	if st != 200 || b != `{"same":true,"v":7}` {
		t.Fatalf("ok: %d %q", st, b)
	}
}

func TestReviewL10CircularRequireSeesPartialExports(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"e.ts": `const a = require('./_private/a'); module.exports = { get(ctx) { return ctx.res.json(a) } }`,
		"_private/a.ts": `
exports.early = 'A'
const b = require('./b')
exports.b = b
`,
		"_private/b.ts": `
const a = require('./a')
module.exports = { sawEarly: a.early, sawType: typeof a }
`,
		"f.ts": `const a = require('./_private/ra'); module.exports = { get(ctx) { return ctx.res.json(a) } }`,
		"_private/ra.ts": `
module.exports = { before: 1 }
const b = require('./rb')
module.exports.after = b.saw
`,
		"_private/rb.ts": `const a = require('./ra'); module.exports = { saw: a.before }`,
	}, envOptions{dev: true})
	if st, b := reviewGet(t, te, "/e"); st != 200 || !strings.Contains(b, `"sawEarly":"A"`) || !strings.Contains(b, `"early":"A"`) {
		t.Fatalf("cycle exports: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/f"); st != 200 || !strings.Contains(b, `"after":1`) {
		t.Fatalf("cycle module.exports: %d %q", st, b)
	}
}

func TestReviewL11RunNotFoundDoesNotCallNextTwice(t *testing.T) {
	t.Parallel()
	// No executors registered: handleRequest's fallthrough e.Next() already
	// produced the 404; +404 must not advance the chain a second time.
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	pg, err := New(app, Config{FS: mapFS(map[string]string{"+404.ejs": `missing`})})
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	nextCalls := 0
	app.OnServe().BindFunc(func(e *core.ServeEvent) error {
		e.Router.BindFunc(func(e *core.RequestEvent) error {
			nextCalls++
			return e.Next()
		})
		return e.Next()
	})
	mux := buildMux(t, app)
	res := doReq(t, mux, http.MethodGet, "/nope", nil, nil)
	bodyString(t, res)
	if res.StatusCode != 404 {
		t.Fatalf("status=%d", res.StatusCode)
	}
	if nextCalls != 1 {
		t.Fatalf("handler chain advanced %d times, want 1", nextCalls)
	}
}

func TestReviewL12Failing404TemplateLoggedOnce(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	te := newTestEnv(t, map[string]string{
		"+404.ejs": `<% throw new Error('404 boom') %>`,
	}, envOptions{configure: func(c *Config) {
		c.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}})
	st, b := reviewGet(t, te, "/missing")
	if st != 404 || !strings.Contains(b, "Not found") {
		t.Fatalf("fallback 404: %d %q", st, b)
	}
	logs := buf.String()
	if !strings.Contains(logs, "404 boom") {
		t.Fatalf("failing +404 not logged: %q", logs)
	}
	if strings.Count(logs, "[pages] request failed") != 1 {
		t.Fatalf("expected one error log, got %q", logs)
	}
}

func TestReviewL9EndpointChecksMethodBeforeLoad(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"e.ts": `let loads = 0; module.exports = { load(ctx) { loads++ }, get(ctx) { return ctx.res.text(String(loads)) } }`,
	})
	for i := 0; i < 2; i++ {
		res := te.req(t, http.MethodDelete, "/e", nil, nil)
		bodyString(t, res)
		if res.StatusCode != 405 {
			t.Fatalf("DELETE status=%d", res.StatusCode)
		}
	}
	if st, b := reviewGet(t, te, "/e"); st != 200 || b != "1" {
		t.Fatalf("load ran before 405 check: %d %q", st, b)
	}
}

func TestReviewL13ParamsObjectIdentity(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"[id].ejs": `<%= ctx.params === params %>|<% const w = new WeakMap(); w.set(params, 1) %><%= w.get(ctx.params) %>|<%= Object(params) === params %>|<%= Object.assign(params, {}) === params %>|<%= Object.setPrototypeOf(params, null) === params %>|<%= Object.freeze(params) === params %>|<%= JSON.stringify(params) %>`,
	}, envOptions{dev: true})
	if st, b := reviewGet(t, te, "/x"); st != 200 || b != `true|1|true|true|true|true|{&#34;id&#34;:&#34;x&#34;}` {
		t.Fatalf("params identity: %d %q", st, b)
	}
}

func TestReviewM6TimeoutInterruptsAndRuntimeClean(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"loop.ejs": `<% while (true) {} %>`,
		"ok.ejs":   `ok`,
	}, envOptions{dev: true, configure: func(c *Config) {
		c.Timeout = 40 * time.Millisecond
	}})
	st, b := reviewGet(t, te, "/loop")
	if st != 500 || !strings.Contains(b, "interrupted") {
		t.Fatalf("timeout: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/ok"); st != 200 || b != "ok" {
		t.Fatalf("after timeout: %d %q", st, b)
	}
	run := te.pages.getRun()
	if err := run(func(vm *goja.Runtime) error {
		_, err := vm.RunString(`1 + 1`)
		return err
	}); err != nil {
		t.Fatalf("runtime not clean after timeout: %v", err)
	}
}

func TestReviewM6ClientDisconnectInterruptsAndRuntimeClean(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"loop.ejs": `<% while (true) {} %>`,
		"ok.ejs":   `ok`,
	}, envOptions{dev: true})
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/loop", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		te.mux.ServeHTTP(rec, req)
		close(done)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not stop after client disconnect")
	}
	if rec.Code != 500 {
		t.Fatalf("disconnect status=%d body=%q", rec.Code, rec.Body.String())
	}
	if st, b := reviewGet(t, te, "/ok"); st != 200 || b != "ok" {
		t.Fatalf("after disconnect: %d %q", st, b)
	}
	run := te.pages.getRun()
	if err := run(func(vm *goja.Runtime) error {
		_, err := vm.RunString(`1 + 1`)
		return err
	}); err != nil {
		t.Fatalf("runtime not clean after disconnect: %v", err)
	}
}

func TestReviewM6TimeoutIgnoredWhenAroundRunProvided(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"work.ejs": `<% let x = 0; for (let i = 0; i < 200000; i++) { x += i } %><%= x %>`,
	}, envOptions{dev: true, configure: func(c *Config) {
		c.Timeout = 1 * time.Nanosecond
		c.AroundRun = func(vm *goja.Runtime, run func() error) error {
			return run()
		}
	}})
	st, b := reviewGet(t, te, "/work")
	if st != 200 || b == "" {
		t.Fatalf("host AroundRun owns deadline, Timeout must be ignored: %d %q", st, b)
	}
}

func TestReviewM1FingerprintBeatsParamRoute(t *testing.T) {
	t.Parallel()
	css := "body{}"
	te := newTestEnv(t, map[string]string{
		"[slug].ejs": `PAGE:<%= params.slug %>`,
		"app.css":    css,
	})
	fp := fingerprintURL("/app.css", sha256Hex([]byte(css)))
	st, b := reviewGet(t, te, fp)
	if st != 200 || b != css {
		t.Fatalf("fingerprint shadowed: %d %q", st, b)
	}
	if res := te.req(t, http.MethodGet, fp, nil, nil); res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("cache-control=%q", res.Header.Get("Cache-Control"))
	}
	if st, b := reviewGet(t, te, "/other"); st != 200 || b != "PAGE:other" {
		t.Fatalf("param route broken: %d %q", st, b)
	}
}

func TestReviewM2EditedRequiredModulePickedUp(t *testing.T) {
	t.Parallel()
	fsys := mapFS(map[string]string{
		"index.ejs":           `<%= data.v %>`,
		"index.ts":            `const lib = require('./_private/lib'); module.exports = { load() { return { v: lib.v } } }`,
		"_private/lib.ts":     `module.exports = { v: 'one' }`,
		"tpl/page.ejs":        `<% const lib = require('./_private/lib') %><%= lib.v %>`,
		"tpl/_private/lib.ts": `module.exports = { v: 'tpl-one' }`,
	})
	te := newTestEnvFS(t, fsys, envOptions{pool: 1})
	if st, b := reviewGet(t, te, "/"); st != 200 || b != "one" {
		t.Fatalf("before: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/tpl/page"); st != 200 || b != "tpl-one" {
		t.Fatalf("tpl before: %d %q", st, b)
	}
	fsys["_private/lib.ts"] = &fstest.MapFile{Data: []byte(`module.exports = { v: 'two' }`)}
	fsys["tpl/_private/lib.ts"] = &fstest.MapFile{Data: []byte(`module.exports = { v: 'tpl-two' }`)}
	if err := te.pages.Reload(); err != nil {
		t.Fatal(err)
	}
	if st, b := reviewGet(t, te, "/"); st != 200 || b != "two" {
		t.Fatalf("after reload page code kept old export: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/tpl/page"); st != 200 || b != "tpl-two" {
		t.Fatalf("after reload template kept old export: %d %q", st, b)
	}
}

func TestReviewL4PocketBaseReservedRoutesBuildError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		files map[string]string
		file  string
		path  string
	}{
		{"api page", map[string]string{"api.ets": "x"}, "api.ets", "/api"},
		{"grouped api page", map[string]string{"(g)/api/x.ets": "x"}, "(g)/api/x.ets", "/api/x"},
		{"api endpoint", map[string]string{"api.ts": "module.exports={}"}, "api.ts", "/api"},
		{"grouped api static", map[string]string{"(g)/api/data.json": "{}"}, "(g)/api/data.json", "/api/data.json"},
		{"nested api folder", map[string]string{"api/x.ets": "x"}, "api/x.ets", "/api/x"},
	}
	for _, tc := range cases {
		_, _, err := newPagesOnly(t, tc.files)
		if err == nil {
			t.Fatalf("%s: expected build error", tc.name)
		}
		msg := err.Error()
		if !strings.Contains(msg, tc.file) || !strings.Contains(msg, tc.path) {
			t.Fatalf("%s: error %q must name %s and %s", tc.name, msg, tc.file, tc.path)
		}
	}
}

func TestReviewL5StaticBodyHeadersAlwaysAgree(t *testing.T) {
	t.Parallel()
	// Small file: served from the bytes that were hashed.
	fsys := mapFS(map[string]string{"app.css": "body{}"})
	te := newTestEnvFS(t, fsys)
	st, b := reviewGet(t, te, "/app.css")
	if st != 200 || b != "body{}" {
		t.Fatalf("small initial: %d %q", st, b)
	}
	oldHash := sha256Hex([]byte(b))
	oldFP := fingerprintURL("/app.css", oldHash)
	fsys["app.css"].Data = []byte("body{color:red}/* much longer than before */")
	res := te.req(t, http.MethodGet, "/app.css", nil, nil)
	b = bodyString(t, res)
	if b != "body{}" || res.Header.Get("Content-Length") != itoa(int64(len(b))) ||
		res.Header.Get("ETag") != `"`+sha256Hex([]byte(b))+`"` {
		t.Fatalf("small stale headers/body mismatch: len=%q etag=%q body=%q", res.Header.Get("Content-Length"), res.Header.Get("ETag"), b)
	}
	if err := te.pages.Reload(); err != nil {
		t.Fatal(err)
	}
	res = te.req(t, http.MethodGet, "/app.css", nil, nil)
	b = bodyString(t, res)
	if b != "body{color:red}/* much longer than before */" || res.Header.Get("Content-Length") != itoa(int64(len(b))) ||
		res.Header.Get("ETag") != `"`+sha256Hex([]byte(b))+`"` {
		t.Fatalf("small after reload mismatch: len=%q etag=%q body=%q", res.Header.Get("Content-Length"), res.Header.Get("ETag"), b)
	}
	if st, _ := reviewGet(t, te, oldFP); st == 200 {
		t.Fatalf("old fingerprint served after reload")
	}

	// Large file: not held in memory; changed file triggers reload and serves
	// the new bytes with matching length/etag. Old fingerprinted URL is gone.
	large := strings.Repeat("a", staticMemoryLimit+1024)
	fsys2 := mapFS(map[string]string{"big.txt": large})
	te2 := newTestEnvFS(t, fsys2)
	if se := te2.pages.table.Load().static["big.txt"]; se == nil || se.data != nil {
		t.Fatalf("large file must not be kept in memory")
	}
	res = te2.req(t, http.MethodGet, "/big.txt", nil, nil)
	b = bodyString(t, res)
	if res.StatusCode != 200 || b != large || res.Header.Get("Content-Length") != itoa(int64(len(large))) {
		t.Fatalf("large initial: %d len=%q bodylen=%d", res.StatusCode, res.Header.Get("Content-Length"), len(b))
	}
	oldBigFP := fingerprintURL("/big.txt", sha256Hex([]byte(large)))
	large2 := strings.Repeat("b", staticMemoryLimit+2048)
	fsys2["big.txt"].Data = []byte(large2)
	res = te2.req(t, http.MethodGet, "/big.txt", nil, nil)
	b = bodyString(t, res)
	if res.StatusCode != 200 || b != large2 ||
		res.Header.Get("Content-Length") != itoa(int64(len(large2))) ||
		res.Header.Get("ETag") != `"`+sha256Hex([]byte(large2))+`"` {
		t.Fatalf("large stale response: %d len=%q etag=%q bodylen=%d body=%q", res.StatusCode, res.Header.Get("Content-Length"), res.Header.Get("ETag"), len(b), b)
	}
	if st, _ := reviewGet(t, te2, oldBigFP); st == 200 {
		t.Fatalf("old large fingerprint served after change")
	}
}

func TestReviewL8TemplateLiteralJavaScriptRoundTrip(t *testing.T) {
	t.Parallel()
	literal := "awkward:\x00\x07\u2028\u2029\U000E0001\U000E0020</script>\\\"'`\n\t€😀"
	te := newTestEnv(t, map[string]string{"index.ejs": literal})
	st, b := reviewGet(t, te, "/")
	if st != 200 || b != literal {
		t.Fatalf("literal round-trip failed: status=%d got=%q want=%q", st, b, literal)
	}
}

func TestReviewL17Static404CachedAndMiddlewareKept(t *testing.T) {
	t.Parallel()
	// Static +404 with no middleware/layout needs no runtime.
	var aroundCalls atomic.Int32
	te := newTestEnv(t, map[string]string{
		"+404.ejs":  `<p>gone</p>`,
		"index.ejs": "home",
	}, envOptions{configure: func(c *Config) {
		c.AroundRun = func(vm *goja.Runtime, run func() error) error {
			aroundCalls.Add(1)
			return run()
		}
	}})
	if st, b := reviewGet(t, te, "/missing"); st != 404 || b != `<p>gone</p>` {
		t.Fatalf("static 404: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/missing2"); st != 404 || b != `<p>gone</p>` {
		t.Fatalf("static 404 second: %d %q", st, b)
	}
	if aroundCalls.Load() != 0 {
		t.Fatalf("static +404 borrowed a runtime %d times", aroundCalls.Load())
	}
	// Docs: root middleware runs first for +404.
	te2 := newTestEnv(t, map[string]string{
		"+middleware.ts": `module.exports = (ctx, next) => { ctx.res.header('X-MW', '1'); return next() }`,
		"+404.ejs":       `<p>gone <%= ctx.req.url.pathname %></p>`,
		"index.ejs":      "home",
	})
	res := te2.req(t, http.MethodGet, "/missing", nil, nil)
	b := bodyString(t, res)
	if res.StatusCode != 404 || res.Header.Get("X-MW") != "1" || !strings.Contains(b, "/missing") {
		t.Fatalf("middleware on 404: %d hdr=%q body=%q", res.StatusCode, res.Header.Get("X-MW"), b)
	}
}

func TestReviewM4ASTAsyncDetectionAndFalseRefusals(t *testing.T) {
	t.Parallel()
	const want = "pages are synchronous on this platform"
	refused := []struct {
		name string
		code string
		line string
	}{
		{"division after i++ bypass", "var i = 1\nvar x = i++ / 2\nvar f = async () => { await g() }\nvar y = 1 / 1\nmodule.exports = {}", "line 3"},
		{"async in template literal expr", "const s = `${(async () => { await g() })()}`\nmodule.exports = {}", "line 1"},
		{"async generator", "async function* gen() { yield 1 }\nmodule.exports = {}", "line 1"},
		{"class async method", "class C { async m() { await x } }\nmodule.exports = {}", "line 1"},
		{"object async method", "const o = { async m() { await x } }\nmodule.exports = {}", "line 1"},
		{"async function expression", "const f = async function() { return 1 }\nmodule.exports = {}", "line 1"},
		{"top-level await", "await Promise.resolve(1)\nmodule.exports = {}", "line 1"},
	}
	for _, tc := range refused {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			_, _, err := newPagesOnly(t, map[string]string{"e.ts": tc.code})
			if err == nil {
				t.Fatalf("expected async build error")
			}
			msg := err.Error()
			if !strings.Contains(msg, want) || !strings.Contains(msg, "e.ts") || !strings.Contains(msg, tc.line) {
				t.Fatalf("error %q must contain %q, e.ts and %q", msg, want, tc.line)
			}
		})
	}
	allowed := []struct {
		name string
		code string
	}{
		{"param named async", `function f(cb, async) { return cb(async) } module.exports = {}`},
		{"method named async", `const o = { async() {} }; module.exports = {}`},
		{"property named await", `const o = { await: 1 }; module.exports = {}`},
		{"ts optional param named async", `function f(async?: boolean) {} module.exports = {}`},
		{"variable named async", `const async = require('async'); module.exports = {}`},
		{"nested template text", "const s = `outer ${ `inner await async` }`; module.exports = {}"},
		{"division", `var i = 1; var x = i++ / 2; var y = 1 / 1; module.exports = {}`},
		{"property call async", `const o = { async() {} }; const v = o.async(); module.exports = {}`},
		{"class method named async", `class C { async() {} }; module.exports = {}`},
	}
	for _, tc := range allowed {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			if _, _, err := newPagesOnly(t, map[string]string{"e.ts": tc.code}); err != nil {
				t.Fatalf("false refusal: %v", err)
			}
		})
	}
}

func TestReviewM4NodeModulesAsyncAllowed(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"e.ts":                            "const pkg = require('mylib'); module.exports = { get(ctx) { return ctx.res.text(pkg.sync()) } }",
		"node_modules/mylib/package.json": `{"main":"index.js"}`,
		"node_modules/mylib/index.js": `async function unused() { await Promise.resolve(1); return 2 }
module.exports = { sync() { return 'lib-ok' } }`,
		"node_modules/mylib/sub.js": `async function alsoUnused() { await 1 }
module.exports = { v: 1 }`,
	})
	if st, b := reviewGet(t, te, "/e"); st != 200 || b != "lib-ok" {
		t.Fatalf("node_modules async package: %d %q", st, b)
	}
}

func TestReviewM3StaticBypassesMiddlewareAndPrivateDownloadWay(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"admin/+middleware.ts":   `module.exports = (ctx, next) => ctx.res.text(401, 'no')`,
		"admin/index.ejs":        `admin-page`,
		"admin/report.csv":       `secret,data`,
		"dl.ts":                  `module.exports = { get(ctx) { return ctx.res.file('_private/dl/secret.txt') } }`,
		"_private/dl/secret.txt": `protected-download`,
	})
	if st, b := reviewGet(t, te, "/admin"); st != 401 || b != "no" {
		t.Fatalf("/admin middleware: %d %q", st, b)
	}
	// Documented: static files are public, middleware does not run for them.
	if st, b := reviewGet(t, te, "/admin/report.csv"); st != 200 || b != "secret,data" {
		t.Fatalf("static bypass expectation: %d %q", st, b)
	}
	if st, b := reviewGet(t, te, "/dl"); st != 200 || b != "protected-download" {
		t.Fatalf("protected download: %d %q", st, b)
	}
	if st, _ := reviewGet(t, te, "/_private/dl/secret.txt"); st == 200 {
		t.Fatalf("private file served directly")
	}
}

func TestReviewL1ResFileRejectsTraversalAndSource(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"file.ts":             `module.exports = { get(ctx) { return ctx.res.file(ctx.req.query('p')) } }`,
		"assets/doc.txt":      `doc-ok`,
		"assets/app.js":       `console.log('client')`,
		"_private/secret.txt": `private-data`,
		"_private/data.json":  `{"ok":true}`,
		"_private/mod.ts":     `module.exports = 1`,
		"page1.ejs":           `page-source`,
		"page2.ets":           `page-source`,
		"doc.md":              `# doc`,
		"+layout.ejs":         `layout-source`,
	}, envOptions{dev: true})
	getP := func(p string) (int, string) {
		return reviewGet(t, te, "/file?p="+url.QueryEscape(p))
	}
	for _, p := range []string{"assets/doc.txt", "_private/secret.txt", "_private/data.json"} {
		st, b := getP(p)
		if st != 200 || (b != "doc-ok" && b != "private-data" && b != `{"ok":true}`) {
			t.Fatalf("allowed %q: %d %q", p, st, b)
		}
	}
	bad := []string{
		"assets/../_private/secret.txt",
		"../_private/secret.txt",
		"../dl.ts",
		"/assets/doc.txt",
		"assets/doc.txt\x00",
		`assets\doc.txt`,
		"_private/mod.ts",
		"file.ts",
		"page1.ejs",
		"page2.ets",
		"doc.md",
		"+layout.ejs",
		"assets/app.js",
	}
	for _, p := range bad {
		st, b := getP(p)
		if st == 200 {
			t.Fatalf("ctx.res.file(%q) unexpectedly succeeded: %q", p, b)
		}
		if strings.Contains(b, "doc-ok") || strings.Contains(b, "private-data") ||
			strings.Contains(b, "module.exports") || strings.Contains(b, "page-source") ||
			strings.Contains(b, "layout-source") {
			t.Fatalf("ctx.res.file(%q) leaked: %q", p, b)
		}
	}
}

func TestReviewM7SchemeBehindProxy(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"url.ejs": `<%= ctx.req.url.origin %>|<%= ctx.req.url.href %>|<% ctx.res.cookie('c', 'v') %>ok`,
	}
	te := newTestEnv(t, files, envOptions{configure: func(c *Config) {
		c.Scheme = func(r *http.Request) string { return "https" }
	}})
	res := te.req(t, http.MethodGet, "http://example.test/url?x=1", nil, nil)
	b := bodyString(t, res)
	if res.StatusCode != 200 || b != "https://example.test|https://example.test/url?x=1|ok" {
		t.Fatalf("https scheme: %d %q", res.StatusCode, b)
	}
	setCookie := strings.Join(res.Header.Values("Set-Cookie"), "\n")
	if !strings.Contains(setCookie, "Secure") {
		t.Fatalf("cookie not Secure behind proxy: %q", setCookie)
	}
	// Nil Scheme keeps today's behaviour.
	te2 := newTestEnv(t, files)
	res = te2.req(t, http.MethodGet, "http://example.test/url", nil, nil)
	b = bodyString(t, res)
	if res.StatusCode != 200 || !strings.HasPrefix(b, "http://example.test|http://example.test/url|") {
		t.Fatalf("default scheme: %d %q", res.StatusCode, b)
	}
	if sc := strings.Join(res.Header.Values("Set-Cookie"), "\n"); strings.Contains(sc, "Secure") {
		t.Fatalf("cookie unexpectedly Secure: %q", sc)
	}
}

type countingFS struct {
	fstest.MapFS
	opens map[string]int
}

func (c *countingFS) Open(name string) (fs.File, error) {
	if c.opens != nil {
		c.opens[name]++
	}
	return c.MapFS.Open(name)
}

func TestReviewL16WatcherSkipsRehashUsingSizeAndMtime(t *testing.T) {
	t.Parallel()
	mt := time.Unix(1700000000, 0)
	files := map[string]string{"a.txt": "aaa", "b.txt": "bbb"}
	cfs := &countingFS{MapFS: fstest.MapFS{}, opens: map[string]int{}}
	for k, v := range files {
		cfs.MapFS[k] = &fstest.MapFile{Data: []byte(v), ModTime: mt}
	}
	// newTestEnvFS accepts fs.FS and builds a table with Watch off.
	te := newTestEnvFS(t, cfs)
	cfs.opens = map[string]int{}
	changed, prev := te.pages.scanTreeChanged(nil)
	if !changed {
		t.Fatal("initial scan should report files")
	}
	if cfs.opens["a.txt"] == 0 || cfs.opens["b.txt"] == 0 {
		t.Fatalf("initial scan did not hash files: %v", cfs.opens)
	}
	cfs.opens = map[string]int{}
	changed, prev = te.pages.scanTreeChanged(prev)
	if changed {
		t.Fatal("unchanged tree reported changed")
	}
	if cfs.opens["a.txt"] != 0 || cfs.opens["b.txt"] != 0 {
		t.Fatalf("unchanged files were re-hashed: %v", cfs.opens)
	}
	// Change only b's size/mtime.
	cfs.MapFS["b.txt"] = &fstest.MapFile{Data: []byte("bbb-longer"), ModTime: mt.Add(time.Second)}
	cfs.opens = map[string]int{}
	changed, _ = te.pages.scanTreeChanged(prev)
	if !changed {
		t.Fatal("changed file not detected")
	}
	if cfs.opens["a.txt"] != 0 {
		t.Fatalf("unchanged a.txt was re-hashed: %v", cfs.opens)
	}
	if cfs.opens["b.txt"] == 0 {
		t.Fatalf("changed b.txt was not re-hashed: %v", cfs.opens)
	}
}
