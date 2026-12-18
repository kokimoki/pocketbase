package pages

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestPageCodeLoadAndHandlers(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"page.ejs": `<%= data.a %>|<%= data.b %>|<%= data.mode %>|<%= params.id %>`,
		"page.ts": `module.exports = {
			load(ctx) { return { a: 1 } },
			get(ctx) { ctx.data.b = 2; ctx.data.mode = 'get' },
			post(ctx) { return { b: ctx.req.body().x, mode: 'post' } },
		}`,
		"[id].ejs": `<%= params.id %>:${ctx.req.method}`,
	})
	// [id] has no code; use page path /page? no params; add params route with code
	te = newTestEnv(t, map[string]string{
		"products/[id].ejs": `<%= data.a %>|<%= data.b %>|<%= data.mode %>|<%= params.id %>`,
		"products/[id].ts": `module.exports = {
			load(ctx) { return { a: 1 } },
			get(ctx) { ctx.data.b = 2; ctx.data.mode = 'get' },
			post(ctx) { return { b: ctx.req.body().x, mode: 'post' } },
		}`,
	})
	res := te.req(t, http.MethodGet, "/products/7", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status %d %s", res.StatusCode, body)
	}
	assertContains(t, body, "1|2|get|7")

	res = te.req(t, http.MethodPost, "/products/7", strings.NewReader(`{"x":"hi"}`), map[string]string{"Content-Type": "application/json"})
	body = bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "1|hi|post|7") {
		t.Fatalf("post: %d %q", res.StatusCode, body)
	}
}

func TestPageStillRendersForAnyMethodWithoutHandler(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"contact.ejs": `<% if (ctx.req.method === 'POST') { %>Thanks <%= ctx.req.body().name %><% } else { %>FORM<% } %>`,
	})
	res := te.req(t, http.MethodPost, "/contact", strings.NewReader("name=Ann"), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "Thanks Ann") {
		t.Fatalf("status %d %q", res.StatusCode, body)
	}
	res = te.req(t, http.MethodGet, "/contact", nil, nil)
	if b := bodyString(t, res); b != "FORM" {
		t.Fatalf("get=%q", b)
	}
}

func TestCtxResMethods(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"json.ts":        `module.exports = { get(ctx) { return ctx.res.json(201, { ok: true, n: 1 }) } }`,
		"json1.ts":       `module.exports = { get(ctx) { return ctx.res.json([1,2]) } }`,
		"text.ts":        `module.exports = { get(ctx) { return ctx.res.text(418, 'teapot') } }`,
		"html.ts":        `module.exports = { get(ctx) { return ctx.res.html('<b>raw</b>') } }`,
		"redir.ts":       `module.exports = { get(ctx) { return ctx.res.redirect('/there', 301) } }`,
		"redir2.ts":      `module.exports = { get(ctx) { return ctx.res.redirect('/there', { status: 303 }) } }`,
		"hdr.ts":         `module.exports = { get(ctx) { ctx.res.status(202).header('X-A', 'b'); return ctx.res.text('ok') } }`,
		"file.ts":        `module.exports = { get(ctx) { return ctx.res.file('assets/x.txt') } }`,
		"file_escape.ts": `module.exports = { get(ctx) { return ctx.res.file('../outside.txt') } }`,
		"assets/x.txt":   `file-body`,
		"page.ejs":       `<% ctx.res.status(404).header('Cache-Control', 'no-store') %><h1>not here</h1>`,
	})
	check := func(path string, status int, want string, headers map[string]string) *http.Response {
		t.Helper()
		res := te.req(t, http.MethodGet, path, nil, nil)
		body := bodyString(t, res)
		if res.StatusCode != status || !strings.Contains(body, want) {
			t.Fatalf("%s: status=%d body=%q (want %d %q)", path, res.StatusCode, body, status, want)
		}
		for k, v := range headers {
			if got := res.Header.Get(k); got != v {
				t.Fatalf("%s header %s=%q want %q", path, k, got, v)
			}
		}
		return res
	}
	check("/json", 201, `"ok":true`, map[string]string{"Content-Type": "application/json"})
	check("/json1", 200, `[1,2]`, nil)
	check("/text", 418, "teapot", nil)
	check("/html", 200, "<b>raw</b>", nil)
	res := check("/redir", 301, "", map[string]string{"Location": "/there"})
	res = check("/redir2", 303, "", map[string]string{"Location": "/there"})
	check("/hdr", 202, "ok", map[string]string{"X-A": "b"})
	check("/file", 200, "file-body", nil)
	check("/page", 404, "not here", map[string]string{"Cache-Control": "no-store"})
	res = te.req(t, http.MethodGet, "/file_escape", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 500 {
		t.Fatalf("escape: %d %q", res.StatusCode, b)
	}
	_ = res
}

func TestResCookiesAndReqCookies(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"set.ts": `module.exports = { get(ctx) {
			ctx.res.cookie('theme', 'dark')
			ctx.res.cookie('prefs', { compact: true })
			ctx.res.cookie('x', 'y', { maxAge: 60, path: '/sub' })
			return ctx.res.text('set')
		} }`,
		"get.ejs": `theme=<%= ctx.req.cookie('theme') %>|prefs=<%= JSON.stringify(ctx.req.cookie('prefs', { json: true })) %>|all=<%= JSON.stringify(ctx.req.cookies()) %>`,
	})
	res := te.req(t, http.MethodGet, "/set", nil, nil)
	bodyString(t, res)
	cookies := res.Cookies()
	if len(cookies) != 3 {
		t.Fatalf("expected 3 cookies, got %d", len(cookies))
	}
	var themes []string
	for _, c := range res.Header.Values("Set-Cookie") {
		themes = append(themes, c)
	}
	joined := strings.Join(themes, "\n")
	if !strings.Contains(joined, "theme=dark") || !strings.Contains(joined, "HttpOnly") || !strings.Contains(joined, "SameSite=Lax") {
		t.Fatalf("set-cookie=%q", joined)
	}
	if !strings.Contains(joined, "prefs=%7B%22compact%22%3Atrue%7D") {
		t.Fatalf("prefs cookie not percent-encoded json: %q", joined)
	}
	// read them back
	reqCookies := []string{}
	for _, c := range cookies {
		reqCookies = append(reqCookies, c.Name+"="+c.Value)
	}
	res = te.req(t, http.MethodGet, "/get", nil, map[string]string{"Cookie": strings.Join(reqCookies, "; ")})
	body := bodyString(t, res)
	assertContains(t, body, "theme=dark")
	assertContains(t, body, "prefs={&#34;compact&#34;:true}")
}

func TestEndpointsAnd405(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"feeds/latest.ts": `module.exports = {
			get(ctx) { return ctx.res.json([{ id: 'abc' }]) },
			post(ctx) { return ctx.res.text(201, 'created') },
		}`,
		"onlypost.ts": `module.exports = { post(ctx) { return ctx.res.text('p') } }`,
		"noreply.ts":  `module.exports = { get(ctx) { return { x: 1 } } }`,
		"index.ts":    `module.exports = { get(ctx) { return ctx.res.text('root endpoint') } }`,
	})
	res := te.req(t, http.MethodGet, "/feeds/latest", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"id":"abc"`) {
		t.Fatalf("latest: %d %q", res.StatusCode, body)
	}
	res = te.req(t, http.MethodPost, "/feeds/latest", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 201 || b != "created" {
		t.Fatalf("post: %d %q", res.StatusCode, b)
	}
	res = te.req(t, http.MethodDelete, "/feeds/latest", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 405 || res.Header.Get("Allow") != "GET, POST" {
		t.Fatalf("405: status=%d allow=%q body=%q", res.StatusCode, res.Header.Get("Allow"), body)
	}
	res = te.req(t, http.MethodGet, "/onlypost", nil, nil)
	bodyString(t, res)
	if res.StatusCode != 405 || res.Header.Get("Allow") != "POST" {
		t.Fatalf("onlypost: status=%d allow=%q", res.StatusCode, res.Header.Get("Allow"))
	}
	res = te.req(t, http.MethodGet, "/noreply", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 500 {
		t.Fatalf("noreply: %d %q", res.StatusCode, body)
	}
	res = te.req(t, http.MethodGet, "/", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "root endpoint" {
		t.Fatalf("root endpoint: %d %q", res.StatusCode, b)
	}
}

func TestCtxEnvLogMetaStoreApp(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"e.ejs":  `env=<%= ctx.env('KK_TEST_ENV') %>|meta=<%= meta('x') %>|metaSet=<%= meta('y', 'v') %>|metaY=<%= meta('y') %>`,
		"log.ts": `module.exports = { get(ctx) { ctx.log.info('hello', 42); ctx.log.debug('dbg'); return ctx.res.text('ok') } }`,
		"store.ts": `module.exports = { get(ctx) {
			const prev = ctx.store('v') || 0
			ctx.store('v', prev + 1)
			return ctx.res.json({ prev, app: typeof ctx.app.findRecordsByFilter })
		} }`,
	}, envOptions{configure: func(c *Config) {
		c.Env = func(name string) (string, bool) {
			if name == "KK_TEST_ENV" {
				return "works", true
			}
			return "", false
		}
	}})
	res := te.req(t, http.MethodGet, "/e", nil, nil)
	body := bodyString(t, res)
	assertContains(t, body, "env=works|meta=|metaSet=v|metaY=v")
	res = te.req(t, http.MethodGet, "/log", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "ok" {
		t.Fatalf("log: %d %q", res.StatusCode, b)
	}
	res = te.req(t, http.MethodGet, "/store", nil, nil)
	bodyString(t, res)
	res = te.req(t, http.MethodGet, "/store", nil, nil)
	body = bodyString(t, res)
	assertContains(t, body, `"prev":1`)
	assertContains(t, body, `"app":"function"`)
}

func TestMiddlewareOrderShortCircuitAndErrors(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"+middleware.ts":        `module.exports = (ctx, next) => { ctx.data.order = ['root'] ; const r = next(); ctx.data.after = true; return r }`,
		"admin/+middleware.ts":  `module.exports = (ctx, next) => { ctx.data.order.push('admin'); if (ctx.req.query('block')) return ctx.res.text(403, 'blocked'); return next() }`,
		"admin/index.ejs":       `<%= data.order.join(',') %>|<%= data.after %>|<%= data.section %>`,
		"admin/index.ts":        `module.exports = { load(ctx) { ctx.data.section = 'admin' } }`,
		"silent/+middleware.ts": `module.exports = (ctx, next) => { }`,
		"silent/index.ejs":      `never`,
		"throw/+middleware.ts":  `module.exports = (ctx, next) => { throw ctx.httpError(400, 'bad input') }`,
		"throw/index.ejs":       `never`,
	}, envOptions{dev: true})
	res := te.req(t, http.MethodGet, "/admin", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "root,admin||admin") {
		t.Fatalf("order: %d %q", res.StatusCode, body)
	}
	res = te.req(t, http.MethodGet, "/admin?block=1", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 403 || b != "blocked" {
		t.Fatalf("block: %d %q", res.StatusCode, b)
	}
	res = te.req(t, http.MethodGet, "/silent", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 500 || !strings.Contains(body, "silent/+middleware.ts") {
		t.Fatalf("silent: %d %q", res.StatusCode, body)
	}
	res = te.req(t, http.MethodGet, "/throw", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 400 || !strings.Contains(body, "bad input") {
		t.Fatalf("throw: %d %q", res.StatusCode, body)
	}
}

func TestCustomErrorAnd404Pages(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"+layout.ejs":    `<shell><%- slot() %></shell>`,
		"+error.ejs":     `<h1><%= ctx.error.status %>:<%= ctx.error.message %></h1>`,
		"+404.ejs":       `<p>missing <%= ctx.req.url.pathname %></p><% if (ctx.req.query('gone')) ctx.res.status(410) %>`,
		"+middleware.ts": `module.exports = (ctx, next) => { ctx.res.header('X-MW', 'yes'); return next() }`,
		"boom.ejs":       `boom page`,
		"boom.ts":        `module.exports = { get(ctx) { throw new Error('kaboom') } }`,
		"nf.ts":          `module.exports = { get(ctx) { throw ctx.httpError(404, 'No such product') } }`,
		"ok.ejs":         `<%= ctx.res.header('X-MW') %>`,
	})
	res := te.req(t, http.MethodGet, "/boom", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 500 || !strings.Contains(body, "<h1>500:Something went wrong</h1>") || !strings.Contains(body, "<shell>") {
		t.Fatalf("boom: %d %q", res.StatusCode, body)
	}
	if strings.Contains(body, "kaboom") || strings.Contains(body, "boom.ts") {
		t.Fatalf("boom leaked details: %q", body)
	}
	// httpError on endpoint -> JSON by default
	te2 := newTestEnv(t, map[string]string{
		"+error.ejs": `ERR:<%= ctx.error.status %>:<%= ctx.error.message %>`,
		"api2.ts":    `module.exports = { get(ctx) { throw ctx.httpError(404, 'No such product') } }`,
	})
	res = te2.req(t, http.MethodGet, "/api2", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 404 || !strings.Contains(body, `"status":404`) || !strings.Contains(body, `"No such product"`) {
		t.Fatalf("endpoint json: %d %q", res.StatusCode, body)
	}
	res = te2.req(t, http.MethodGet, "/api2", nil, map[string]string{"Accept": "text/html,application/xhtml+xml"})
	body = bodyString(t, res)
	if res.StatusCode != 404 || !strings.Contains(body, "ERR:404:No such product") {
		t.Fatalf("endpoint html: %d %q", res.StatusCode, body)
	}
	// httpError on page without +error
	te3 := newTestEnv(t, map[string]string{
		"nf.ts": `module.exports = { get(ctx) { throw ctx.httpError(404, 'Missing') } }`,
	})
	res = te3.req(t, http.MethodGet, "/nf", nil, map[string]string{"Accept": "application/json"})
	body = bodyString(t, res)
	// endpoint with Accept json -> JSON
	if res.StatusCode != 404 || !strings.Contains(body, `"Missing"`) {
		t.Fatalf("endpoint json no +error: %d %q", res.StatusCode, body)
	}
	// 404 page
	res = te.req(t, http.MethodGet, "/does-not-exist", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 404 || !strings.Contains(body, "missing /does-not-exist") || res.Header.Get("X-MW") != "yes" {
		t.Fatalf("404: %d %q hdr=%q", res.StatusCode, body, res.Header.Get("X-MW"))
	}
	res = te.req(t, http.MethodGet, "/does-not-exist?gone=1", nil, nil)
	bodyString(t, res)
	if res.StatusCode != 410 {
		t.Fatalf("404 override status: %d", res.StatusCode)
	}
	res = te.req(t, http.MethodPost, "/does-not-exist", nil, nil)
	bodyString(t, res)
	if res.StatusCode != 404 {
		t.Fatalf("post unmatched: %d", res.StatusCode)
	}
	// /api/health unaffected
	res = te.req(t, http.MethodGet, "/api/health", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, `"code":200`) {
		t.Fatalf("health: %d %q", res.StatusCode, body)
	}
}

func TestRoundTripFormAndMultipartFiles(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"form.ejs": `name=<%= data.name %>|tags=<%= data.tags.join(',') %>|h=<%= ctx.req.header('x-test') %>`,
		"form.ts":  `module.exports = { post(ctx) { const b = ctx.req.body(); return { name: b.name, tags: b.tags } } }`,
		"upload.ts": `module.exports = { post(ctx) {
			const files = ctx.req.files('avatar')
			return ctx.res.json({ count: files.length, name: files.length ? files[0].name : null })
		} }`,
	})
	form := url.Values{}
	form.Set("name", "Bob")
	form.Add("tags", "a")
	form.Add("tags", "b")
	res := te.req(t, http.MethodPost, "/form", strings.NewReader(form.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded", "X-Test": "1"})
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "name=Bob|tags=a,b|h=1") {
		t.Fatalf("form: %d %q", res.StatusCode, body)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("avatar", "pic.txt")
	_, _ = fw.Write([]byte("hello"))
	_ = mw.Close()
	res = te.req(t, http.MethodPost, "/upload", &buf, map[string]string{"Content-Type": mw.FormDataContentType()})
	body = bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("upload: %d %q", res.StatusCode, body)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(body), &data); err != nil || data["count"].(float64) != 1 {
		t.Fatalf("upload json: %q %v", body, err)
	}
	name, _ := data["name"].(string)
	if !strings.HasPrefix(name, "pic") || !strings.HasSuffix(name, ".txt") {
		t.Fatalf("upload name: %q", name)
	}
}

func TestRequireAndResolve(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"_private/shout.ts":            `module.exports = (s: string) => String(s).toUpperCase()`,
		"_private/data.json":           `{"x": 5}`,
		"_private/theme.css":           `body { color: blue; }`,
		"products/_private/queries.ts": `module.exports = { answer: () => 42 }`,
		"products/index.ejs":           `<% const shout = ctx.resolve('shout'); const q = ctx.resolve('queries'); const mod = require('./_private/queries'); %><%= shout('hi') %>|<%= q.answer() %>|<%= mod.answer() %>|<%- ctx.resolve('theme.css', { mode: 'style' }) %>|<%= ctx.resolve('data.json').x %>`,
		"products/index.ts":            `const { answer } = require('./_private/queries'); module.exports = { load(ctx) { return { n: answer() } } }`,
	})
	res := te.req(t, http.MethodGet, "/products", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status %d %s", res.StatusCode, body)
	}
	assertContains(t, body, "HI|42|42")
	assertContains(t, body, "<style>body { color: blue; }</style>")
	assertContains(t, body, "|5")
}

func TestRuntimeTemplateErrorLine(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"err.ejs": "line1\nline2\n<%= nope.x %>\n",
	}, envOptions{dev: true})
	res := te.req(t, http.MethodGet, "/err", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 500 || !strings.Contains(body, "err.ejs: line 3") {
		t.Fatalf("runtime err: %d %q", res.StatusCode, body)
	}
}

func TestAuthNullAndHeader(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"auth.ejs": `<%= ctx.auth ? ctx.auth.getString('email') : 'anon' %>`,
	})
	res := te.req(t, http.MethodGet, "/auth", nil, nil)
	if b := bodyString(t, res); b != "anon" {
		t.Fatalf("auth=%q", b)
	}
}
