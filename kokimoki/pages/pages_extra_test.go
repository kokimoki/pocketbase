package pages

import (
	"net/http"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestAllPageCodeMethodsAndRedirectSkipsTemplate(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"all.ejs": `<%= data.method %>`,
		"all.ts": `module.exports = {
			load(ctx) { return { loaded: true } },
			get(ctx) { return { method: 'get' } },
			post(ctx) { return { method: 'post' } },
			put(ctx) { return { method: 'put' } },
			patch(ctx) { return { method: 'patch' } },
			delete(ctx) { return { method: 'delete' } },
		}`,
		"redir.ejs": `NOT-RENDERED`,
		"redir.ts":  `module.exports = { post(ctx) { return ctx.res.redirect('/all', 303) } }`,
	})
	for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		res := te.req(t, m, "/all", nil, nil)
		body := bodyString(t, res)
		if res.StatusCode != 200 || body != strings.ToLower(m) {
			t.Fatalf("%s: %d %q", m, res.StatusCode, body)
		}
	}
	res := te.req(t, http.MethodPost, "/redir", nil, nil)
	bodyString(t, res)
	if res.StatusCode != 303 || res.Header.Get("Location") != "/all" {
		t.Fatalf("redirect: %d loc=%q", res.StatusCode, res.Header.Get("Location"))
	}
}

func TestJSBesidePageIsStaticNotCode(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"about.ejs":  `<%= typeof data.x %>`,
		"about.js":   `console.log('browser script')`,
		"types.d.ts": `declare const x: number`,
	})
	res := te.req(t, http.MethodGet, "/about", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 || body != "undefined" {
		t.Fatalf("page: %d %q", res.StatusCode, body)
	}
	res = te.req(t, http.MethodGet, "/about.js", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "console.log('browser script')" {
		t.Fatalf("about.js static: %d %q", res.StatusCode, b)
	}
	res = te.req(t, http.MethodGet, "/types.d.ts", nil, nil)
	bodyString(t, res)
	if res.StatusCode == 200 {
		t.Fatalf("d.ts should not be served")
	}
}

func TestReqURLQueryAllHeadersIPEventAndCtxHelpers(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"index.ejs":         `<%= ctx.req.method %>|<%= ctx.req.url.pathname %>|<%= ctx.req.url.search %>|<%= ctx.req.query('tag', { all: true }).join(',') %>|<%= ctx.req.query('missing') === undefined %>|<%= ctx.req.header('x-none') %>|<%= ctx.req.header('X-Test') %>|<%= typeof ctx.req.ip %>|<%= typeof ctx.req.event %>|<%= JSON.stringify(ctx.req.query('missing', { all: true })) %>`,
		"raw.ejs":           `<%- ctx.resolve('note.txt', { mode: 'raw' }) %>|<%- ctx.resolve('app.js', { mode: 'script' }) %>`,
		"_private/note.txt": `hello <b>`,
		"_private/app.js":   `console.log(1)`,
	})
	res := te.req(t, http.MethodGet, "/?sort=a&tag=red&tag=blue", nil, map[string]string{"X-Test": "yes"})
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status %d %q", res.StatusCode, body)
	}
	assertContains(t, body, "GET|/|?sort=a&amp;tag=red&amp;tag=blue|red,blue|true||yes|string|object|[]")
	res = te.req(t, http.MethodGet, "/raw", nil, nil)
	body = bodyString(t, res)
	assertContains(t, body, "hello <b>")
	assertContains(t, body, "<script>console.log(1)</script>")
}

func TestWellKnownServedAndGroupLayoutMiddleware(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		".well-known/security.txt": `Contact: me`,
		"(site)/+layout.ejs":       `SITE<%- slot() %>`,
		"(site)/+middleware.ts":    `module.exports = (ctx, next) => { ctx.data.g = 'g'; return next() }`,
		"(site)/index.ejs":         `<%= data.g %>-home`,
		"other.ejs":                `other`,
		"+middleware.js":           `module.exports = (ctx, next) => { ctx.res.header('X-Root', '1'); return next() }`,
	})
	res := te.req(t, http.MethodGet, "/.well-known/security.txt", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "Contact: me" {
		t.Fatalf("well-known: %d %q", res.StatusCode, b)
	}
	res = te.req(t, http.MethodGet, "/", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 || body != "SITEg-home" || res.Header.Get("X-Root") != "1" {
		t.Fatalf("group: %d %q root=%q", res.StatusCode, body, res.Header.Get("X-Root"))
	}
	res = te.req(t, http.MethodGet, "/other", nil, nil)
	if b := bodyString(t, res); b != "other" {
		t.Fatalf("other=%q", b)
	}
}

func TestResSentAndClearCookie(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"index.ejs": `<% if (ctx.res.sent) { %>bad<% } else { %>ok<% } %>`,
		"clear.ts":  `module.exports = { get(ctx) { ctx.res.cookie('a', 'b'); ctx.res.clearCookie('a'); return ctx.res.text('x') } }`,
	})
	res := te.req(t, http.MethodGet, "/", nil, nil)
	if b := bodyString(t, res); b != "ok" {
		t.Fatalf("sent=%q", b)
	}
	res = te.req(t, http.MethodGet, "/clear", nil, nil)
	if b := bodyString(t, res); b != "x" {
		t.Fatalf("clear body=%q", b)
	}
	if len(res.Cookies()) < 2 {
		t.Fatalf("expected two cookies, got %d", len(res.Cookies()))
	}
}

func TestAuthRecordFromAuthorizationHeader(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"auth.ejs": `<%= ctx.auth ? ctx.auth.getString('email') : 'anon' %>`,
	})
	col := core.NewAuthCollection("members")
	if err := te.app.Save(col); err != nil {
		t.Fatal(err)
	}
	rec := core.NewRecord(col)
	rec.Set("email", "a@b.com")
	rec.SetPassword("12345678")
	if err := te.app.Save(rec); err != nil {
		t.Fatal(err)
	}
	token, err := rec.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	res := te.req(t, http.MethodGet, "/auth", nil, map[string]string{"Authorization": token})
	body := bodyString(t, res)
	if res.StatusCode != 200 || body != "a@b.com" {
		t.Fatalf("auth: %d %q", res.StatusCode, body)
	}
}

func TestRequireNodeModulesInPages(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"node_modules/hello/index.js": `module.exports = { hi: (n) => 'hi ' + n }`,
		"node_modules/plain.js":       `module.exports = 7`,
		"index.ejs":                   `<% const h = require('hello'); const p = require('plain'); %><%= h.hi('x') %>|<%= p %>`,
		"code.ejs":                    `<%= data.v %>`,
		"code.ts":                     `const h = require('hello'); module.exports = { load(ctx) { return { v: h.hi('code') } } }`,
	})
	res := te.req(t, http.MethodGet, "/", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "hi x|7") {
		t.Fatalf("node_modules: %d %q", res.StatusCode, body)
	}
	res = te.req(t, http.MethodGet, "/code", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "hi code") {
		t.Fatalf("node_modules code: %d %q", res.StatusCode, body)
	}
}

func TestMarkdownAutolinkAndCtxHttpErrorPage(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"links.md": `Visit https://example.com now.`,
		"nf.ejs":   `not`,
		"nf.ts":    `module.exports = { get(ctx) { throw ctx.httpError(404, 'Missing page') } }`,
	}, envOptions{dev: true})
	res := te.req(t, http.MethodGet, "/links", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `<a href="https://example.com">https://example.com</a>`) {
		t.Fatalf("autolink: %d %q", res.StatusCode, body)
	}
	res = te.req(t, http.MethodGet, "/nf", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 404 || !strings.Contains(body, "Missing page") {
		t.Fatalf("page httpError: %d %q", res.StatusCode, body)
	}
}

func TestStaticFileNamedIndexAndGroupStaticURL(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"(marketing)/brochure.pdf": `PDF`,
		"docs/index":               `bare`,
	})
	res := te.req(t, http.MethodGet, "/brochure.pdf", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "PDF" {
		t.Fatalf("group static: %d %q", res.StatusCode, b)
	}
	res = te.req(t, http.MethodGet, "/docs/index", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "bare" {
		t.Fatalf("bare index static: %d %q", res.StatusCode, b)
	}
}
