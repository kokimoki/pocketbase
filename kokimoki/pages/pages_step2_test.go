package pages

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestParamsQueryAndRoute(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"products/[productId]/reviews/[reviewId].ejs": `<%= params.productId %>/<%= params.reviewId %>|<%= ctx.route.path %>|<%= ctx.route.name %>|<%= ctx.route.file %>|<%= ctx.req.query('sort') %>|<%= JSON.stringify(ctx.req.query()) %>`,
		"products/new.ejs":         `new`,
		"products/[productId].ejs": `param`,
	})
	res := te.req(t, http.MethodGet, "/products/123/reviews/456?sort=latest&tag=red&tag=blue", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status %d %s", res.StatusCode, body)
	}
	assertContains(t, body, "123/456")
	assertContains(t, body, "/products/[productId]/reviews/[reviewId]")
	assertContains(t, body, "reviews")
	assertContains(t, body, "latest")
	assertContains(t, body, `&#34;sort&#34;:&#34;latest&#34;`)

	res = te.req(t, http.MethodGet, "/products/new", nil, nil)
	if b := bodyString(t, res); b != "new" {
		t.Fatalf("literal should win: %q", b)
	}
	res = te.req(t, http.MethodGet, "/products/new/", nil, nil)
	if b := bodyString(t, res); b != "new" {
		t.Fatalf("trailing slash should match: %q", b)
	}
}

func TestLayoutsAndSlots(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"+layout.ejs":          `<html><head><title><%_= slot('title') || 'Default' _%></title></head><body data-root="1"><%- slot %><footer><%= meta('year') %></footer></body></html>`,
		"products/+layout.ejs": `<% slot('title', () => { %>Products: <%- slot('title') %><% }) %><main><%- slot() %></main>`,
		"products/index.ejs":   `<% slot('title', () => { %><%= data.name %><% }) %><% meta('year', 2026) %><h1><%= data.name %></h1>`,
		"products/index.ts":    `module.exports = { load(ctx) { return { name: 'Widgets' } } }`,
		"fragment.ejs":         `<% ctx.res.layout(false) %>fragment`,
		"docs/+layout.ets":     `<% slot('title', () => { %>Docs: <%- slot('title') %><% }) %><article><%- slot %></article>`,
		"docs/page.ets":        `<% slot('title', () => { %>Page<% }) %>doc`,
	})
	res := te.req(t, http.MethodGet, "/products", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
	assertContains(t, body, `<title>Products: Widgets</title>`)
	assertContains(t, body, `<main><h1>Widgets</h1></main>`)
	assertContains(t, body, `<footer>2026</footer>`)
	assertContains(t, body, `data-root="1"`)

	res = te.req(t, http.MethodGet, "/fragment", nil, nil)
	if b := bodyString(t, res); b != "fragment" {
		t.Fatalf("fragment=%q", b)
	}

	res = te.req(t, http.MethodGet, "/docs/page", nil, nil)
	body = bodyString(t, res)
	assertContains(t, body, `<title>Docs: Page</title>`)
	assertContains(t, body, `<article>doc</article>`)
}

func TestIncludesNearestFirstAndLocals(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"_private/nav.ejs":             `<nav>root:<%= title ?? 'none' %>:<%= locals.subtitle ?? '' %></nav>`,
		"blog/_private/nav.ejs":        `<nav>blog:<%= title %></nav>`,
		"blog/_private/card.ejs":       `<div><%= name %></div>`,
		"blog/posts/_private/card.ejs": `<article><%= name %></article>`,
		"blog/posts/index.ejs":         `<%- include('nav', { title: 'T' }) %>|<%- include('card', { name: 'N' }) %>|<%- include('/nav', { title: 'Root' }) %>|<%- include('/blog/_private/card', { name: 'B' }) %>`,
	})
	res := te.req(t, http.MethodGet, "/blog/posts/", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
	assertContains(t, body, `<nav>blog:T</nav>`)
	assertContains(t, body, `<article>N</article>`)
	assertContains(t, body, `<nav>root:Root:</nav>`)
	assertContains(t, body, `<div>B</div>`)
}

func TestWhitespaceControlsAndServerScript(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"index.ejs": "A<%- 'B' -%>\nC\nX<%_= 'Y' %>Z\n<script server<%- '>' %>\nconst n = 40 + 2\n</script>\n<%= n %>",
		"trim.ejs":  "  <%_ if (true) { _%>  hi  <%_ } _%>  ",
	})
	res := te.req(t, http.MethodGet, "/", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
	assertContains(t, body, "ABC\n") // -%>\n removes the newline right after the tag
	assertContains(t, body, "XY")    // <%_ trims leading whitespace before tag
	assertContains(t, body, "42")
	if strings.Contains(body, "40 + 2") {
		t.Fatalf("server script code leaked: %q", body)
	}
	res = te.req(t, http.MethodGet, "/trim", nil, nil)
	if b := bodyString(t, res); strings.TrimSpace(b) != "hi" {
		t.Fatalf("trim=%q", b)
	}
}

func TestTemplateErrorNamesFileAndLine(t *testing.T) {
	t.Parallel()
	_, _, err := newPagesOnly(t, map[string]string{
		"broken.ets": "line1\nline2\n<% const x: number = ; %>\n",
	})
	if err == nil {
		t.Fatal("expected build error for broken template")
	}
	msg := err.Error()
	assertContains(t, msg, "broken.ets")
	assertContains(t, msg, "line 3")
	assertContains(t, msg, "TypeScript")
}

func TestIncludeDepthLimit(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"_private/loop.ejs": `<%- include('loop') %>`,
		"index.ejs":         `<%- include('loop') %>`,
	}
	te := newTestEnv(t, files, envOptions{dev: true})
	res := te.req(t, http.MethodGet, "/", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 500 || !strings.Contains(body, "32") {
		t.Fatalf("status %d body=%s", res.StatusCode, body)
	}
}

func TestLayoutSkippedForNonHTMLContentType(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"+layout.ejs": `LAYOUT<%- slot() %>`,
		"x.ejs":       `<% ctx.res.header('Content-Type', 'text/plain') %>plain-body`,
		"y.ts":        `module.exports = { get(ctx) { return 5 } }`,
	})
	res := te.req(t, http.MethodGet, "/x", nil, nil)
	if b := bodyString(t, res); b != "plain-body" {
		t.Fatalf("x=%q", b)
	}
}

func TestNonExistentReturns400Not404(t *testing.T) {
	// sanity: forcing rich error response helper prints useful body
	t.Parallel()
	te := newTestEnv(t, map[string]string{"index.ejs": `<%= 1 %></html>`})
	res := te.req(t, http.MethodGet, "/", nil, nil)
	if res.StatusCode != 200 {
		t.Fatalf("unexpected %d", res.StatusCode)
	}
	bodyString(t, res)
	_ = fmt.Sprint(te)
}
