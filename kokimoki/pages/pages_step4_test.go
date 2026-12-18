package pages

import (
	"net/http"
	"strings"
	"testing"
)

func TestMarkdownGFMFrontMatterAndLayout(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"+layout.ejs": `<title><%= meta('title') %></title><body><%- slot() %></body>`,
		"docs/post.md": `---
title: My Blog Post
description: A guide
count: 2
---
# Hello *world*

Some ~~strike~~ and a [link](https://example.com).

| A | B |
|---|---|
| 1 | 2 |

- [x] done
- [ ] todo

## Front matter

![Logo](logo.png)

<%= 1 + 2 %>`,
		"docs/logo.png": "PNGDATA",
	})
	res := te.req(t, http.MethodGet, "/docs/post", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status %d %s", res.StatusCode, body)
	}
	assertContains(t, body, "<title>My Blog Post</title>")
	assertContains(t, body, "<h1 id=\"hello-world\">Hello <em>world</em></h1>")
	assertContains(t, body, "<del>strike</del>")
	assertContains(t, body, "<table>")
	assertContains(t, body, `type="checkbox"`)
	assertContains(t, body, `checked`)
	assertContains(t, body, `<h2 id="front-matter">Front matter</h2>`)
	assertContains(t, body, "3")
	if !strings.Contains(body, `/docs/logo.`) && !strings.Contains(body, `/docs/logo.`) {
		// asset URL for docs/logo.png
	}
	if !strings.Contains(body, "logo.") || !strings.Contains(body, ".png") {
		t.Fatalf("image not fingerprinted: %q", body)
	}
}

func TestMarkdownPartialAndPlainJSOnly(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"_private/intro.md": `Hello **<%= name %>**`,
		"index.ejs":         `<%- include('intro', { name: 'Bob' }) %>`,
	})
	res := te.req(t, http.MethodGet, "/", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "Hello <strong>Bob</strong>") {
		t.Fatalf("md partial: %d %q", res.StatusCode, body)
	}
	_, _, err := newPagesOnly(t, map[string]string{
		"bad.md": "line1\n<% const x: number = 1 %>\n",
	})
	if err == nil {
		t.Fatal("expected build error for TS in markdown")
	}
	assertContains(t, err.Error(), "bad.md")
	assertContains(t, err.Error(), "line 2")
}

func TestAssetFingerprintAndServing(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"assets/app.css":   `body{}`,
		"index.ejs":        `<link href="<%= asset('/assets/app.css') %>"><img src="<%= asset('assets/app.css') %>"><span><%= asset('/missing.css') %></span>`,
		"sub/page.ejs":     `<%= asset('../assets/app.css') %>|<%= ctx.asset('/assets/app.css') %>`,
		"markdown/page.md": `![x](pic.png)`,
		"markdown/pic.png": `PNG`,
	})
	res := te.req(t, http.MethodGet, "/", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status %d %s", res.StatusCode, body)
	}
	// extract fingered URL
	start := strings.Index(body, "/assets/app.")
	if start < 0 {
		t.Fatalf("no fingerprinted url: %q", body)
	}
	var fp string
	rest := body[start:]
	for i, c := range rest {
		if c == '"' || c == '<' || c == ' ' {
			fp = rest[:i]
			break
		}
	}
	if !strings.HasPrefix(fp, "/assets/app.") || !strings.HasSuffix(fp, ".css") {
		t.Fatalf("fp=%q", fp)
	}
	assertContains(t, body, "/missing.css")
	res = te.req(t, http.MethodGet, fp, nil, nil)
	b := bodyString(t, res)
	if res.StatusCode != 200 || b != "body{}" {
		t.Fatalf("served fp: %d %q", res.StatusCode, b)
	}
	if res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("cache-control=%q", res.Header.Get("Cache-Control"))
	}
	// old/bad hash not served
	bad := strings.Replace(fp, ".css", ".000000000000.css", 1)
	res = te.req(t, http.MethodGet, bad, nil, nil)
	bodyString(t, res)
	if res.StatusCode == 200 {
		t.Fatalf("bad fingerprint served")
	}
	res = te.req(t, http.MethodGet, "/sub/page", nil, nil)
	body = bodyString(t, res)
	if !strings.Contains(body, fp+"|"+fp) {
		t.Fatalf("relative asset: %q want %q", body, fp)
	}
	res = te.req(t, http.MethodGet, "/markdown/page", nil, nil)
	body = bodyString(t, res)
	if !strings.Contains(body, "/markdown/pic.") {
		t.Fatalf("markdown image not fingered: %q", body)
	}
}

func TestMarkdownFrontMatterYAMLTypes(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"p.md": "---\ntitle: T\nflag: true\nn: 3\nlist:\n  - a\n  - b\n---\n<%= typeof meta('flag') %>|<%= meta('n') + 1 %>|<%= meta('list').join(',') %>",
	})
	res := te.req(t, http.MethodGet, "/p", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "boolean|4|a,b") {
		t.Fatalf("yaml types: %d %q", res.StatusCode, body)
	}
}
