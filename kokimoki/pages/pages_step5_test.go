package pages

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestTypeScriptStrippedNotChecked(t *testing.T) {
	t.Parallel()
	te := newTestEnv(t, map[string]string{
		"p.ejs": `<%= data.x %>|<%= data.typed %>`,
		"p.ts": `type Product = { name: string; cents: number }
			const p: Product = { name: 'W', cents: 5 }
			const wrong: number = "not a number" // type error must not be reported
			module.exports = {
				load(ctx: any): object {
					return { x: p.name, typed: true as boolean }
				},
			}`,
		"etstyped.ets": `<% type X = { a: number }
			const v: X = { a: 3 }
			const s: string = 5 as unknown as string %>
<%= v.a %>|<%= typeof s %>`,
		"esm.ts": `const handlers = {
			load(ctx: { data: any }) { return { esm: 'yes' } },
		}
		export default handlers`,
		"esm.ejs": `<%= data.esm %>`,
	})
	res := te.req(t, http.MethodGet, "/p", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "W|true") {
		t.Fatalf("typed handler: %d %q", res.StatusCode, body)
	}
	res = te.req(t, http.MethodGet, "/etstyped", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "3|number") {
		t.Fatalf("typed template: %d %q", res.StatusCode, body)
	}
	res = te.req(t, http.MethodGet, "/esm", nil, nil)
	body = bodyString(t, res)
	if res.StatusCode != 200 || !strings.Contains(body, "yes") {
		t.Fatalf("esm default: %d %q", res.StatusCode, body)
	}
}

func TestAsyncCompileTimeRefused(t *testing.T) {
	t.Parallel()
	const wantMsg = "pages are synchronous on this platform"
	cases := []struct {
		name  string
		files map[string]string
		file  string
		line  string
	}{
		{"page handler async method", map[string]string{
			"p.ejs": `x`,
			"p.ts":  "// line1\nmodule.exports = {\n  async load(ctx) { return { a: 1 } }\n}",
		}, "p.ts", "line 3"},
		{"page handler async function export", map[string]string{
			"p.ejs": `x`,
			"p.ts":  "// line1\nmodule.exports = { get: async function(ctx) {} }",
		}, "p.ts", "line 2"},
		{"endpoint async arrow", map[string]string{
			"e.ts": "// line1\nmodule.exports = { get: async (ctx) => ctx.res.text('x') }",
		}, "e.ts", "line 2"},
		{"middleware async", map[string]string{
			"+middleware.ts": "// line1\nmodule.exports = async (ctx, next) => next()",
			"index.ejs":      `x`,
		}, "+middleware.ts", "line 2"},
		{"private module async", map[string]string{
			"_private/m.ts": "// line1\nmodule.exports = { async x() {} }",
			"index.ejs":     `<% ctx.resolve('m') %>ok`,
		}, "_private/m.ts", "line 2"},
		{"template await", map[string]string{
			"index.ejs": "line1\n<% const x = await 1 %>",
		}, "index.ejs", "line 2"},
		{"markdown await", map[string]string{
			"index.md": "line1\n<% const x = await 1 %>",
		}, "index.md", "line 2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := newPagesOnly(t, tc.files)
			if err == nil {
				t.Fatalf("expected build error containing %q", wantMsg)
			}
			msg := err.Error()
			if !strings.Contains(msg, wantMsg) || !strings.Contains(msg, tc.file) || !strings.Contains(msg, tc.line) {
				t.Fatalf("build error %q must contain %q, %q and %q", msg, wantMsg, tc.file, tc.line)
			}
		})
	}
}

func TestAsyncRuntimeRefused(t *testing.T) {
	t.Parallel()
	const wantMsg = "pages are synchronous on this platform"
	linePattern := regexp.MustCompile(`(?i)(\bline\s+[0-9]+\b|\.[A-Za-z0-9]+:[0-9]+)`)
	cases := []struct {
		name  string
		files map[string]string
		path  string
		file  string
		msg   string
	}{
		{"returned promise endpoint", map[string]string{
			"e.ts": `module.exports = { get(ctx) { return Promise.resolve(1) } }`,
		}, "/e", "e.ts", "Promise/thenable"},
		{"returned thenable page load", map[string]string{
			"p.ejs": `x`,
			"p.ts":  `module.exports = { load(ctx) { return { then(res) { res(1) } } } }`,
		}, "/p", "p.ts", "Promise/thenable"},
		{"returned thenable middleware", map[string]string{
			"+middleware.ts": `module.exports = (ctx, next) => { next(); return Promise.resolve() }`,
			"index.ejs":      `x`,
		}, "/", "+middleware.ts", "Promise/thenable"},
		{"printing promise", map[string]string{
			"index.ejs": `<%= Promise.resolve(1) %>`,
		}, "/", "index.ejs", "Promise"},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/dev", func(t *testing.T) {
			te := newTestEnv(t, tc.files, envOptions{dev: true})
			res := te.req(t, http.MethodGet, tc.path, nil, nil)
			body := bodyString(t, res)
			if res.StatusCode < 400 || !strings.Contains(body, wantMsg) {
				t.Fatalf("expected refusal with %q, got %d %q", wantMsg, res.StatusCode, body)
			}
		})
		t.Run(tc.name+"/non-dev", func(t *testing.T) {
			te := newTestEnv(t, tc.files)
			res := te.req(t, http.MethodGet, tc.path, nil, nil)
			body := bodyString(t, res)
			if res.StatusCode != 500 || !strings.Contains(body, "Something went wrong") {
				t.Fatalf("expected generic 500, got %d %q", res.StatusCode, body)
			}
			if strings.Contains(body, wantMsg) || strings.Contains(body, tc.file) || strings.Contains(body, tc.msg) || linePattern.MatchString(body) {
				t.Fatalf("non-dev response leaked details: %q", body)
			}
		})
	}
}

func TestOutFeaturesRefused(t *testing.T) {
	t.Parallel()
	// Build-refused tree features.
	startup := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"tsx page", map[string]string{"about.tsx": `export default () => <div/>`}, "TSX"},
		{"jsx page", map[string]string{"about.jsx": `export default () => <div/>`}, "TSX"},
		{"tsx layout", map[string]string{"+layout.tsx": `x`}, "TSX"},
		{"tsx private", map[string]string{"_private/Card.tsx": `x`}, "TSX"},
		{"tsx error", map[string]string{"+error.tsx": `x`}, "TSX"},
		{"config", map[string]string{"+config.ts": `module.exports = { plugins: [] }`}, "config"},
		{"config subfolder", map[string]string{"sub/+config.ts": `module.exports = {}`}, "config"},
	}
	for _, tc := range startup {
		t.Run(tc.name, func(t *testing.T) {
			app, err := tests.NewTestApp()
			if err != nil {
				t.Fatal(err)
			}
			defer app.Cleanup()
			_, err = New(app, Config{FS: mapFS(tc.files)})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "line 1") {
				t.Fatalf("expected startup error containing %q and a line, got %v", tc.want, err)
			}
		})
	}

	runtime := []struct {
		name string
		js   string
		want string
	}{
		{"realtime", `ctx.realtime.subscribe()`, "realtime"},
		{"flash function", `ctx.flash()`, "flash"},
		{"redirect flash", `ctx.res.redirect('/x', { flash: 'saved' })`, "flash"},
		{"session", `ctx.session.signIn()`, "session"},
		{"pb", `ctx.pb().collection('x')`, "ctx.pb"},
		{"sse", `ctx.res.sse()`, "sse"},
	}
	for _, tc := range runtime {
		t.Run(tc.name+"/dev", func(t *testing.T) {
			te := newTestEnv(t, map[string]string{
				"index.ejs": `<% ` + tc.js + ` %>x`,
			}, envOptions{dev: true})
			res := te.req(t, http.MethodGet, "/", nil, nil)
			body := bodyString(t, res)
			if res.StatusCode != 500 || !strings.Contains(strings.ToLower(body), tc.want) || !strings.Contains(body, "not supported on this platform") {
				t.Fatalf("expected refusal naming %q, got %d %q", tc.want, res.StatusCode, body)
			}
		})
		t.Run(tc.name+"/non-dev", func(t *testing.T) {
			te := newTestEnv(t, map[string]string{
				"index.ejs": `<% ` + tc.js + ` %>x`,
			})
			res := te.req(t, http.MethodGet, "/", nil, nil)
			body := bodyString(t, res)
			if res.StatusCode != 500 || !strings.Contains(body, "Something went wrong") {
				t.Fatalf("expected generic 500, got %d %q", res.StatusCode, body)
			}
			if strings.Contains(strings.ToLower(body), tc.want) || strings.Contains(body, "not supported") || strings.Contains(body, "index.ejs") || strings.Contains(body, "flash") {
				t.Fatalf("non-dev response leaked details: %q", body)
			}
		})
	}
}
