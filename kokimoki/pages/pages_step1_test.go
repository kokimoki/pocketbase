package pages

import (
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestPlainEJSThroughExecutors(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"index.ejs": `<h1><%= 1 + 1 %></h1>
<p><%= '<b>"x"</b>' %></p>
<p><%- '<b>raw</b>' %></p>
<%# this is a comment %>
<%= null %>`,
	})
	res := te.req(t, http.MethodGet, "/", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 {
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
	assertContains(t, body, "<h1>2</h1>")
	assertContains(t, body, "<p>&lt;b&gt;&#34;x&#34;&lt;/b&gt;</p>")
	assertContains(t, body, "<p><b>raw</b></p>")
	if strings.Contains(body, "comment") {
		t.Fatalf("comment rendered: %q", body)
	}
	if res.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("content type %q", res.Header.Get("Content-Type"))
	}
}

func TestRouteTableBasics(t *testing.T) {
	t.Parallel()
	_, pg, err := newPagesOnly(t, map[string]string{
		"index.ets":                       `home`,
		"about.ets":                       `about`,
		`docs/index.md`:                   `# docs`,
		`docs/routing.md`:                 `# routing`,
		`products/[id].ets`:               `product`,
		`[org]/[repo]/index.ejs`:          `repo`,
		`(marketing)/pricing.ets`:         `pricing`,
		`(site)/products/new.ets`:         `new product`,
		`products/[id]/reviews/[rid].ets`: `review`,
		`feeds/latest.ts`:                 `module.exports = { get(ctx) { return ctx.res.json({}) } }`,
		`assets/app.css`:                  `body{}`,
		`.well-known/security.txt`:        `Contact: x`,
		`node_modules/pkg/index.js`:       `module.exports = 1`,
		`-drafts/x.ets`:                   `draft`,
		`.hidden/x.ets`:                   `hidden`,
		`_private/partial.ets`:            `partial`,
		`_other/ignored.ets`:              `ignored`,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range pg.Routes() {
		got[r.Path] = r.Kind + ":" + r.File
	}
	want := map[string]string{
		"/":                            "page:index.ets",
		"/about":                       "page:about.ets",
		"/docs":                        "page:docs/index.md",
		"/docs/routing":                "page:docs/routing.md",
		"/products/[id]":               "page:products/[id].ets",
		"/[org]/[repo]":                "page:[org]/[repo]/index.ejs",
		"/pricing":                     "page:(marketing)/pricing.ets",
		"/products/new":                "page:(site)/products/new.ets",
		"/products/[id]/reviews/[rid]": "page:products/[id]/reviews/[rid].ets",
		"/feeds/latest":                "endpoint:feeds/latest.ts",
		"/assets/app.css":              "static:assets/app.css",
		"/.well-known/security.txt":    "static:.well-known/security.txt",
	}
	for p, w := range want {
		if got[p] != w {
			t.Errorf("route %s = %q, want %q (all=%v)", p, got[p], w, got)
		}
	}
	for p := range got {
		if strings.Contains(p, "node_modules") || strings.Contains(p, "draft") || strings.Contains(p, "hidden") || strings.Contains(p, "partial") || strings.Contains(p, "ignored") {
			t.Errorf("unexpected route %s", p)
		}
	}
}

func TestRouteTableStartupErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"api folder", map[string]string{"api/x.ets": "x"}, "api"},
		{"page static conflict", map[string]string{"foo.ets": "x", "foo": "static"}, "claimed"},
		{"endpoint page conflict", map[string]string{"feed.ts": "module.exports={}", "feed/index.ets": "x"}, "claimed"},
		{"param partial", map[string]string{"post-[id].ets": "x"}, "parameter"},
		{"bad layout md", map[string]string{"+layout.md": "x"}, "Markdown"},
		{"top-only error in subfolder", map[string]string{"sub/+error.ets": "x"}, "top"},
		{"unknown plus", map[string]string{"+weird.ets": "x"}, "framework"},
		{"duplicate layouts", map[string]string{"+layout.ets": "x", "+layout.ejs": "y"}, "layout"},
		{"two pages same url", map[string]string{"a.ets": "x", "a.ejs": "y"}, "claim"},
		{"duplicate param names shape", map[string]string{"[a].ets": "x", "[b].ets": "y"}, "claimed"},
		{"tsx refused", map[string]string{"x.tsx": "x"}, "TSX"},
		{"config refused", map[string]string{"+config.ts": "module.exports={}"}, "config"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, err := tests.NewTestApp()
			if err != nil {
				t.Fatal(err)
			}
			defer app.Cleanup()
			_, err = New(app, Config{FS: mapFS(tc.files)})
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestStaticServingAndIgnoredNames(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"assets/app.css":      `body { color: red; }`,
		"favicon.ico":         "x",
		"secret.txt":          "top",
		"_private/secret.ets": "secret",
		"-drafts/note.txt":    "note",
		".env":                "SECRET=1",
		"index.ejs":           `home`,
	})
	res := te.req(t, http.MethodGet, "/assets/app.css", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 || body != `body { color: red; }` {
		t.Fatalf("static: %d %q", res.StatusCode, body)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Fatalf("content type %q", ct)
	}
	etag := res.Header.Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	res2 := te.req(t, http.MethodGet, "/assets/app.css", nil, map[string]string{"If-None-Match": etag})
	bodyString(t, res2)
	if res2.StatusCode != 304 {
		t.Fatalf("expected 304, got %d", res2.StatusCode)
	}
	for _, p := range []string{"/_private/secret.ets", "/-drafts/note.txt", "/.env"} {
		r := te.req(t, http.MethodGet, p, nil, nil)
		b := bodyString(t, r)
		if r.StatusCode == 200 || strings.Contains(b, "secret") || strings.Contains(b, "note") && !strings.Contains(b, "404") {
			if r.StatusCode == 200 {
				t.Errorf("%s should not be served: %d %q", p, r.StatusCode, b)
			}
		}
	}
}

func TestNoPagesRegistersNothing(t *testing.T) {
	t.Parallel()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	pg, err := New(app, Config{FS: nil})
	if err != nil {
		t.Fatal(err)
	}
	if pg.enabled {
		t.Fatal("expected nil FS disabled")
	}
	// missing folder via os.DirFS
	pg2, err := New(app, Config{FS: osDirFS(t.TempDir() + "/missing")})
	if err != nil {
		t.Fatal(err)
	}
	if pg2.enabled {
		t.Fatal("expected missing folder disabled")
	}
	var _ fs.FS
}
