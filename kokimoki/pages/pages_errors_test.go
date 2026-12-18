package pages

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"github.com/dop251/goja"
)

type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func newLogCapture() (*slog.Logger, *logCapture) {
	c := &logCapture{}
	l := slog.New(slog.NewJSONHandler(c, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return l, c
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *logCapture) records(t *testing.T) []map[string]any {
	t.Helper()
	c.mu.Lock()
	raw := c.buf.String()
	c.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func hasProblem(problems []error, parts ...string) bool {
	for _, p := range problems {
		ok := true
		for _, part := range parts {
			if !strings.Contains(p.Error(), part) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func TestBuildErrorCollectsAllProblemsWithFileAndLine(t *testing.T) {
	t.Parallel()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	_, err = New(app, Config{FS: mapFS(map[string]string{
		"api/x.ets":      `x`,
		"a.ets":          `x`,
		"a.ejs":          `y`,
		"syntax.ets":     "line1\nline2\n<% const x = ; %>\n",
		"async.ts":       "// one\nmodule.exports = {\n  async load(ctx) {}\n}\n",
		"x.tsx":          `<div/>`,
		"+config.ts":     `module.exports = {}`,
		"feed.ts":        `module.exports = {}`,
		"feed/index.ets": `x`,
	})})
	if err == nil {
		t.Fatal("expected BuildError")
	}
	var be *BuildError
	if !errors.As(err, &be) {
		t.Fatalf("expected *BuildError, got %T: %v", err, err)
	}
	if len(be.Problems) < 7 {
		t.Fatalf("expected all problems at once, got %d: %v", len(be.Problems), be)
	}
	if u, ok := err.(interface{ Unwrap() []error }); !ok || len(u.Unwrap()) != len(be.Problems) {
		t.Fatalf("Unwrap should expose all problems")
	}
	for i, p := range be.Problems {
		if !strings.Contains(p.Error(), "line ") || !strings.Contains(p.Error(), ":") {
			t.Errorf("problem %d lacks file/line: %q", i, p.Error())
		}
		if !strings.Contains(be.Error(), p.Error()) {
			t.Errorf("Error() missing problem %d", i)
		}
	}
	checks := [][]string{
		{"api/", "line 1", "api/"},
		{"syntax.ets", "line 3", "TypeScript"},
		{"async.ts", "line 3", "pages are synchronous on this platform"},
		{"x.tsx", "line 1", "TSX"},
		{"+config.ts", "line 1", "config"},
		{"feed.ts", "feed/index.ets", "line 1"},
		{"a.ets", "a.ejs", "line 1"},
	}
	for _, want := range checks {
		if !hasProblem(be.Problems, want...) {
			t.Errorf("missing build problem containing %v; all:\n%s", want, be.Error())
		}
	}
}

func TestReloadBuildErrorKeepsOldTableAndLogs(t *testing.T) {
	t.Parallel()
	fsys := mapFS(map[string]string{"index.ejs": `v1`})
	logger, logs := newLogCapture()
	te := newTestEnvFS(t, fsys, envOptions{configure: func(c *Config) { c.Logger = logger }})
	res := te.req(t, http.MethodGet, "/", nil, nil)
	if b := bodyString(t, res); b != "v1" {
		t.Fatalf("initial=%q", b)
	}
	fsys["bad.ets"] = &fstest.MapFile{Data: []byte("line1\n<% const x = ; %>\n")}
	fsys["x.tsx"] = &fstest.MapFile{Data: []byte(`<div/>`)}
	fsys["+config.ts"] = &fstest.MapFile{Data: []byte(`module.exports = {}`)}
	err := te.pages.Reload()
	if err == nil {
		t.Fatal("expected reload error")
	}
	var be *BuildError
	if !errors.As(err, &be) || len(be.Problems) < 3 {
		t.Fatalf("expected BuildError with 3+ problems, got %T %v", err, err)
	}
	// old table keeps serving
	res = te.req(t, http.MethodGet, "/", nil, nil)
	if b := bodyString(t, res); b != "v1" {
		t.Fatalf("after failed reload=%q", b)
	}
	recs := logs.records(t)
	if len(recs) != 1 {
		t.Fatalf("expected one reload log record, got %d: %v", len(recs), recs)
	}
	if recs[0]["level"] != "ERROR" || !strings.Contains(recs[0]["msg"].(string), "reload failed") {
		t.Fatalf("unexpected log record: %v", recs[0])
	}
	errText, _ := recs[0]["error"].(string)
	for _, want := range []string{"bad.ets: line 2", "x.tsx: line 1", "+config.ts: line 1"} {
		if !strings.Contains(errText, want) {
			t.Fatalf("reload log missing %q: %q", want, errText)
		}
	}
	// fixing the tree makes reload succeed again
	delete(fsys, "bad.ets")
	delete(fsys, "x.tsx")
	delete(fsys, "+config.ts")
	if err := te.pages.Reload(); err != nil {
		t.Fatal(err)
	}
}

func TestNonDevErrorsHideDetailsAndLogFullDetail(t *testing.T) {
	t.Parallel()
	linePattern := regexp.MustCompile(`(?i)(\bline\s+[0-9]+\b|\.[A-Za-z0-9]+:[0-9]+)`)
	cases := []struct {
		name        string
		files       map[string]string
		path        string
		routeFile   string
		errFile     string
		secret      string
		wantStack   bool
		wantLine    bool
		wantGeneric string
		extraCheck  func(t *testing.T, body string)
		setup       func(c *Config)
	}{
		{
			name: "handler throw page with +error",
			files: map[string]string{
				"+error.ejs": `<% const e = ctx.error %>keys=<%= Object.keys(e).sort().join(',') %>|status=<%= e.status %>|msg=<%= e.message %>`,
				"throw.ejs":  `page`,
				"throw.ts":   "module.exports = {\n  get(ctx) {\n    throw new Error('SECRET_HANDLER_MESSAGE')\n  },\n}\n",
			},
			path:        "/throw",
			routeFile:   "throw.ejs",
			errFile:     "throw.ts",
			secret:      "SECRET_HANDLER_MESSAGE",
			wantStack:   true,
			wantLine:    true,
			wantGeneric: "keys=message,status|status=500|msg=Something went wrong",
		},
		{
			name: "handler throw page without +error",
			files: map[string]string{
				"throw.ejs": `page`,
				"throw.ts":  "module.exports = {\n  get(ctx) {\n    throw new Error('SECRET_HANDLER_MESSAGE')\n  },\n}\n",
			},
			path:        "/throw",
			routeFile:   "throw.ejs",
			errFile:     "throw.ts",
			secret:      "SECRET_HANDLER_MESSAGE",
			wantStack:   true,
			wantLine:    true,
			wantGeneric: "Something went wrong",
		},
		{
			name: "endpoint throw JSON",
			files: map[string]string{
				"e.ts": "module.exports = {\n  get(ctx) {\n    throw new Error('SECRET_ENDPOINT')\n  },\n}\n",
			},
			path:        "/e",
			routeFile:   "e.ts",
			errFile:     "e.ts",
			secret:      "SECRET_ENDPOINT",
			wantStack:   true,
			wantLine:    true,
			wantGeneric: `"message":"Something went wrong"`,
			extraCheck: func(t *testing.T, body string) {
				if !strings.Contains(body, `"status":500`) {
					t.Fatalf("expected JSON 500: %q", body)
				}
			},
		},
		{
			name: "template runtime error",
			files: map[string]string{
				"err.ejs": "line1\n<%= missingThing.secret %>\n",
			},
			path:        "/err",
			routeFile:   "err.ejs",
			errFile:     "err.ejs",
			secret:      "missingThing",
			wantStack:   true,
			wantLine:    true,
			wantGeneric: "Something went wrong",
		},
		{
			name: "async runtime returned promise",
			files: map[string]string{
				"p.ejs": `page`,
				"p.ts":  "module.exports = {\n  get(ctx) {\n    return Promise.resolve(1)\n  },\n}\n",
			},
			path:        "/p",
			routeFile:   "p.ejs",
			errFile:     "p.ts",
			secret:      "pages are synchronous on this platform",
			wantLine:    true,
			wantGeneric: "Something went wrong",
		},
		{
			name: "OUT flash",
			files: map[string]string{
				"index.ejs": `<% ctx.flash() %>x`,
			},
			path:        "/",
			routeFile:   "index.ejs",
			errFile:     "index.ejs",
			secret:      "flash messages",
			wantStack:   true,
			wantLine:    true,
			wantGeneric: "Something went wrong",
		},
		{
			name: "AroundRun abort",
			files: map[string]string{
				"index.ejs": `never`,
			},
			path:        "/",
			routeFile:   "index.ejs",
			errFile:     "",
			secret:      "SECRET_ABORT",
			wantGeneric: "Something went wrong",
			setup: func(c *Config) {
				c.AroundRun = func(vm *goja.Runtime, run func() error) error {
					return errors.New("SECRET_ABORT")
				}
			},
		},
		{
			name: "AroundRun panic",
			files: map[string]string{
				"index.ejs": `never`,
			},
			path:        "/",
			routeFile:   "index.ejs",
			errFile:     "",
			secret:      "SECRET_PANIC",
			wantGeneric: "Something went wrong",
			setup: func(c *Config) {
				c.AroundRun = func(vm *goja.Runtime, run func() error) error {
					panic("SECRET_PANIC")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := newLogCapture()
			opts := envOptions{configure: func(c *Config) {
				c.Logger = logger
				if tc.setup != nil {
					tc.setup(c)
				}
			}}
			te := newTestEnv(t, tc.files, opts)
			res := te.req(t, http.MethodGet, tc.path, nil, nil)
			body := bodyString(t, res)
			if res.StatusCode != 500 || !strings.Contains(body, tc.wantGeneric) {
				t.Fatalf("expected generic 500, got %d %q", res.StatusCode, body)
			}
			if tc.extraCheck != nil {
				tc.extraCheck(t, body)
			}
			// No source file name, line pattern, error message or stack leaks.
			for name := range tc.files {
				if strings.Contains(body, name) {
					t.Fatalf("body leaked file name %q: %q", name, body)
				}
			}
			if tc.errFile != "" && strings.Contains(body, tc.errFile) {
				t.Fatalf("body leaked error file %q: %q", tc.errFile, body)
			}
			if strings.Contains(body, tc.secret) {
				t.Fatalf("body leaked error message %q: %q", tc.secret, body)
			}
			if linePattern.MatchString(body) {
				t.Fatalf("body leaked line number: %q", body)
			}
			for _, leak := range []string{"at ", "stack", "Error:", "TypeError"} {
				if strings.Contains(body, leak) {
					t.Fatalf("body leaked %q: %q", leak, body)
				}
			}

			recs := logs.records(t)
			if len(recs) != 1 {
				t.Fatalf("expected exactly one log record, got %d: %v", len(recs), recs)
			}
			rec := recs[0]
			if rec["level"] != "ERROR" || !strings.Contains(rec["msg"].(string), "request failed") {
				t.Fatalf("log not at error level: %v", rec)
			}
			if rec["method"] != "GET" || rec["path"] != tc.path || rec["route_file"] != tc.routeFile {
				t.Fatalf("missing request context in log: %v", rec)
			}
			if rec["file"] != tc.errFile {
				t.Fatalf("log file=%v want %q: %v", rec["file"], tc.errFile, rec)
			}
			if tc.wantLine {
				line, ok := rec["line"].(float64)
				if !ok || line < 1 {
					t.Fatalf("log missing positive line: %v", rec)
				}
			}
			msg, _ := rec["message"].(string)
			if !strings.Contains(msg, tc.secret) {
				t.Fatalf("log message %q missing %q", msg, tc.secret)
			}
			errVal, _ := rec["error"].(string)
			if !strings.Contains(errVal, tc.secret) {
				t.Fatalf("log error %q missing %q", errVal, tc.secret)
			}
			if tc.wantStack {
				stack, _ := rec["stack"].(string)
				if stack == "" {
					t.Fatalf("log missing JS stack: %v", rec)
				}
				if tc.errFile != "" && !strings.Contains(stack, tc.errFile) {
					t.Fatalf("stack %q does not mention %q", stack, tc.errFile)
				}
			}
		})
	}
}

func TestDevModeStillShowsFullDetails(t *testing.T) {
	t.Parallel()
	logger, logs := newLogCapture()
	te := newTestEnv(t, map[string]string{
		"throw.ejs": `page`,
		"throw.ts":  "module.exports = {\n  get(ctx) {\n    throw new Error('SECRET_DEV_MESSAGE')\n  },\n}\n",
	}, envOptions{dev: true, configure: func(c *Config) { c.Logger = logger }})
	res := te.req(t, http.MethodGet, "/throw", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 500 {
		t.Fatalf("status %d", res.StatusCode)
	}
	for _, want := range []string{"SECRET_DEV_MESSAGE", "throw.ts", "line 3", "at get"} {
		if !strings.Contains(body, want) {
			t.Fatalf("dev body missing %q: %q", want, body)
		}
	}
	if recs := logs.records(t); len(recs) != 1 {
		t.Fatalf("expected one log record, got %d", len(recs))
	}
}

func TestNonDevInterruptAndPanicHideDetails(t *testing.T) {
	t.Parallel()
	linePattern := regexp.MustCompile(`(?i)(\bline\s+[0-9]+\b|\.[A-Za-z0-9]+:[0-9]+)`)

	// Interrupt through AroundRun.
	logger, logs := newLogCapture()
	var rely atomic.Bool
	rely.Store(true)
	te := newTestEnv(t, map[string]string{
		"loop.ejs": `<% while (true) {} %>`,
		"ok.ejs":   `still-works`,
	}, envOptions{configure: func(c *Config) {
		c.Logger = logger
		c.AroundRun = func(vm *goja.Runtime, run func() error) error {
			if rely.CompareAndSwap(true, false) {
				timer := time.AfterFunc(30*time.Millisecond, func() { vm.Interrupt("SECRET_DEADLINE") })
				defer timer.Stop()
				return run()
			}
			return run()
		}
	}})
	res := te.req(t, http.MethodGet, "/loop", nil, nil)
	body := bodyString(t, res)
	if res.StatusCode != 500 || !strings.Contains(body, "Something went wrong") {
		t.Fatalf("interrupt non-dev: %d %q", res.StatusCode, body)
	}
	if strings.Contains(body, "SECRET_DEADLINE") || strings.Contains(body, "loop.ejs") || strings.Contains(body, "interrupted") || linePattern.MatchString(body) {
		t.Fatalf("interrupt non-dev leaked: %q", body)
	}
	recs := logs.records(t)
	if len(recs) != 1 || recs[0]["route_file"] != "loop.ejs" || recs[0]["method"] != "GET" || recs[0]["path"] != "/loop" {
		t.Fatalf("interrupt log: %v", recs)
	}
	if msg, _ := recs[0]["message"].(string); !strings.Contains(msg, "SECRET_DEADLINE") {
		t.Fatalf("interrupt log message missing detail: %v", recs[0])
	}
	res = te.req(t, http.MethodGet, "/ok", nil, nil)
	if b := bodyString(t, res); res.StatusCode != 200 || b != "still-works" {
		t.Fatalf("runtime not clean after interrupt: %d %q", res.StatusCode, b)
	}
	if len(logs.records(t)) != 1 {
		t.Fatalf("successful request logged unexpectedly")
	}
}
