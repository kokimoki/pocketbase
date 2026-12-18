package pages

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/jsvm"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func mapFS(files map[string]string) fstest.MapFS {
	m := fstest.MapFS{}
	for name, content := range files {
		m[name] = &fstest.MapFile{Data: []byte(content)}
	}
	return m
}

type testEnv struct {
	app   *tests.TestApp
	pages *Pages
	mux   http.Handler
}

type envOptions struct {
	pool      int
	hooks     map[string]string
	dev       bool
	configure func(*Config)
}

func newTestEnv(t *testing.T, files map[string]string, opts ...envOptions) *testEnv {
	t.Helper()
	return newTestEnvFS(t, mapFS(files), opts...)
}

func newTestEnvFS(t *testing.T, fsys fs.FS, opts ...envOptions) *testEnv {
	t.Helper()
	var o envOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.pool == 0 {
		o.pool = 1
	}
	var app *tests.TestApp
	var err error
	if o.dev {
		app, err = tests.NewTestAppWithConfig(core.BaseAppConfig{IsDev: true})
	} else {
		app, err = tests.NewTestApp()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	cfg := Config{FS: fsys}
	if o.configure != nil {
		o.configure(&cfg)
	}
	pg, err := New(app, cfg)
	if err != nil {
		t.Fatalf("pages.New: %v", err)
	}
	t.Cleanup(pg.Close)

	hooksDir := t.TempDir()
	for name, content := range o.hooks {
		if err := writeFile(hooksDir, name, content); err != nil {
			t.Fatal(err)
		}
	}
	jsvm.MustRegister(app, jsvm.Config{
		HooksDir:      hooksDir,
		MigrationsDir: t.TempDir(),
		TypesDir:      t.TempDir(),
		HooksPoolSize: o.pool,
		OnInit:        pg.OnInit,
		OnExecutors:   pg.OnExecutors,
	})

	mux := buildMux(t, app)
	return &testEnv{app: app, pages: pg, mux: mux}
}

func newPagesOnly(t *testing.T, files map[string]string) (*tests.TestApp, *Pages, error) {
	t.Helper()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	pg, err := New(app, Config{FS: mapFS(files)})
	if err == nil {
		t.Cleanup(pg.Close)
	}
	return app, pg, err
}

func buildMux(t *testing.T, app core.App) http.Handler {
	t.Helper()
	pbRouter, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	serveEvent := new(core.ServeEvent)
	serveEvent.App = app
	serveEvent.Router = pbRouter
	var mux http.Handler
	err = app.OnServe().Trigger(serveEvent, func(e *core.ServeEvent) error {
		var berr error
		mux, berr = e.Router.BuildMux()
		return berr
	})
	if err != nil {
		t.Fatalf("OnServe: %v", err)
	}
	return mux
}

func (te *testEnv) req(t *testing.T, method, target string, body io.Reader, headers map[string]string) *http.Response {
	t.Helper()
	return doReq(t, te.mux, method, target, body, headers)
}

func doReq(t *testing.T, mux http.Handler, method, target string, body io.Reader, headers map[string]string) *http.Response {
	t.Helper()
	var rd io.Reader
	if body != nil {
		rd = body
	}
	req := httptest.NewRequest(method, target, rd)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Result()
}

func bodyString(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeFile(dir, name, content string) error {
	return writeFileMode(dir, name, content)
}

func writeFileMode(dir, name, content string) error {
	// small helper avoiding os import duplication in test files
	return writeOSFile(dir, name, content)
}

func assertContains(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Fatalf("expected %q to contain %q", got, want)
	}
}

var _ fs.FS = fstest.MapFS{}
