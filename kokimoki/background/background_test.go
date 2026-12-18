package background

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/jsvm"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"github.com/dop251/goja"
)

type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

type loggingApp struct {
	*tests.TestApp
	logger *slog.Logger
}

func (a *loggingApp) Logger() *slog.Logger {
	return a.logger
}

type envOptions struct {
	config   Config
	poolSize int
	hooks    map[string]string
	bindings map[string]any
	init     func(vm *goja.Runtime)
}

type env struct {
	testApp *tests.TestApp
	app     *loggingApp
	bg      *Background
	logs    *logCapture
}

func newEnv(t *testing.T, opts envOptions) *env {
	t.Helper()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(testApp.Cleanup)

	logs := &logCapture{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	app := &loggingApp{TestApp: testApp, logger: logger}

	bg := New(app, opts.config)
	env := &env{testApp: testApp, app: app, bg: bg, logs: logs}

	hooksDir := t.TempDir()
	for name, content := range opts.hooks {
		if err := os.WriteFile(filepath.Join(hooksDir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if len(opts.hooks) == 0 {
		if err := os.WriteFile(filepath.Join(hooksDir, "test.pb.js"), []byte("// test\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	err = jsvm.Register(app, jsvm.Config{
		HooksDir:      hooksDir,
		MigrationsDir: t.TempDir(),
		TypesDir:      t.TempDir(),
		HooksPoolSize: opts.poolSize,
		OnInit: func(vm *goja.Runtime) {
			bg.OnInit(vm)
			for name, fn := range opts.bindings {
				vm.Set(name, fn)
			}
			if opts.init != nil {
				opts.init(vm)
			}
		},
		OnExecutors: func(run func(call func(vm *goja.Runtime) error) error) {
			bg.OnExecutors(run)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	return env
}

func serve(t *testing.T, app core.App, method, path string) *httptest.ResponseRecorder {
	t.Helper()

	baseRouter, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}

	serveEvent := new(core.ServeEvent)
	serveEvent.App = app
	serveEvent.Router = baseRouter

	recorder := httptest.NewRecorder()

	err = app.OnServe().Trigger(serveEvent, func(e *core.ServeEvent) error {
		mux, err := e.Router.BuildMux()
		if err != nil {
			return err
		}

		req := httptest.NewRequest(method, path, nil)
		mux.ServeHTTP(recorder, req)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return recorder
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func waitForLog(t *testing.T, logs *logCapture, substr string) {
	t.Helper()
	waitFor(t, 3*time.Second, fmt.Sprintf("log containing %q (got %q)", substr, logs.String()), func() bool {
		return strings.Contains(logs.String(), substr)
	})
}

func waitRunningZero(t *testing.T, bg *Background) {
	t.Helper()
	waitFor(t, 3*time.Second, "background calls to finish", func() bool {
		return bg.Running() == 0
	})
}

func waitIdle(t *testing.T, bg *Background) {
	t.Helper()
	waitFor(t, 3*time.Second, "background calls and queue to finish", func() bool {
		return bg.Running() == 0 && bg.Waiting() == 0
	})
}

func numberToInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}

func TestCallOutlivesHookAndData(t *testing.T) {
	entered := make(chan map[string]any, 1)
	release := make(chan struct{})
	finished := make(chan struct{}, 1)

	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 4, MaxLifetime: 5 * time.Second},
		poolSize: 2,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/start", (e) => {
				$background.run((data) => {
					__bgEntered(data);
					__bgFinish();
				}, { job: { id: "j-1", nested: { count: 7 } }, active: true });

				return e.json(202, { started: true });
			});
		`},
		bindings: map[string]any{
			"__bgEntered": func(data map[string]any) {
				entered <- data
				<-release
			},
			"__bgFinish": func() {
				finished <- struct{}{}
			},
		},
	})

	rec := serve(t, env.app, "GET", "/start")
	if rec.Code != 202 {
		t.Fatalf("Expected 202, got %d: %s", rec.Code, rec.Body.String())
	}

	select {
	case <-finished:
		t.Fatal("background call finished before the hook response")
	default:
	}

	var data map[string]any
	select {
	case data = <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the background call to enter")
	}

	job, ok := data["job"].(map[string]any)
	if !ok {
		t.Fatalf("Expected nested job object, got %#v", data)
	}
	if job["id"] != "j-1" {
		t.Fatalf("Expected job.id j-1, got %#v", job["id"])
	}
	nested, ok := job["nested"].(map[string]any)
	if !ok {
		t.Fatalf("Expected nested.nested object, got %#v", job)
	}
	if n, ok := numberToInt64(nested["count"]); !ok || n != 7 {
		t.Fatalf("Expected nested.count 7, got %#v", nested["count"])
	}
	if data["active"] != true {
		t.Fatalf("Expected active true, got %#v", data["active"])
	}

	close(release)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the background call to finish")
	}
	waitRunningZero(t, env.bg)
}

func TestCallCannotSeeCallerLocals(t *testing.T) {
	marker := make(chan struct{}, 1)

	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 4, MaxLifetime: 5 * time.Second},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/locals", (e) => {
				const localOnly = 42;
				$background.run(() => {
					__localsResult(localOnly);
				});
				return e.string(200, "ok");
			});
			routerAdd("GET", "/ok", (e) => e.string(200, "still-ok"));
		`},
		bindings: map[string]any{
			"__localsResult": func(v any) {
				marker <- struct{}{}
			},
		},
	})

	rec := serve(t, env.app, "GET", "/locals")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	waitForLog(t, env.logs, "ReferenceError")
	if !strings.Contains(env.logs.String(), "localOnly") {
		t.Fatalf("Expected log to mention localOnly, got %q", env.logs.String())
	}

	select {
	case <-marker:
		t.Fatal("background function saw the caller's local variable")
	default:
	}

	waitRunningZero(t, env.bg)

	// the app and pooled runtime keep working after the recovered error
	rec = serve(t, env.app, "GET", "/ok")
	if rec.Code != 200 || rec.Body.String() != "still-ok" {
		t.Fatalf("Expected app to keep working, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestConcurrencyCap(t *testing.T) {
	entered := make(chan chan struct{}, 4)
	finished := make(chan struct{}, 4)

	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 2, MaxLifetime: 5 * time.Second},
		poolSize: 4,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/block", (e) => {
				$background.run(() => {
					__block();
				});
				return e.string(200, "started");
			});
			routerAdd("GET", "/try", (e) => {
				try {
					$background.run(() => {
						__block();
					});
					return e.string(200, "started");
				} catch (err) {
					return e.string(409, err.message);
				}
			});
		`},
		bindings: map[string]any{
			"__block": func() {
				release := make(chan struct{})
				entered <- release
				<-release
				finished <- struct{}{}
			},
		},
	})

	rec := serve(t, env.app, "GET", "/block")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	firstRelease := <-entered

	rec = serve(t, env.app, "GET", "/block")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	secondRelease := <-entered

	if got := env.bg.Running(); got != 2 {
		t.Fatalf("Expected Running() == 2, got %d", got)
	}

	rec = serve(t, env.app, "GET", "/try")
	if rec.Code != 409 {
		t.Fatalf("Expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	expected := "$background.run: 2 background calls are already running (the limit for this app)"
	if rec.Body.String() != expected {
		t.Fatalf("Expected body %q, got %q", expected, rec.Body.String())
	}

	close(firstRelease)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first call to finish")
	}
	waitFor(t, 2*time.Second, "Running() == 1", func() bool {
		return env.bg.Running() == 1
	})

	rec = serve(t, env.app, "GET", "/block")
	if rec.Code != 200 {
		t.Fatalf("Expected new call to start, got %d: %s", rec.Code, rec.Body.String())
	}
	var thirdRelease chan struct{}
	select {
	case thirdRelease = <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the new call to start")
	}

	close(secondRelease)
	close(thirdRelease)
	for i := 0; i < 2; i++ {
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for calls to finish")
		}
	}
	waitRunningZero(t, env.bg)
}

func TestLifetimeInterruptAndPoolClean(t *testing.T) {
	var nextID atomic.Int64
	started := make(chan int64, 1)
	quickDone := make(chan struct{}, 1)

	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 2, MaxLifetime: 100 * time.Millisecond},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			$background.run(() => {
				__recordStarted(__vmId());
				while (true) {}
			});

			routerAdd("GET", "/quick", (e) => {
				$background.run(() => {
					__quickDone();
				});
				return e.string(200, "ok");
			});

			routerAdd("GET", "/check", (e) => {
				// note: upstream's hook wrapper sets __args while a hook runs,
				// so only package-owned temporaries can be checked here.
				const leftover = [];
				if (typeof globalThis.__background_data !== "undefined") leftover.push("__background_data");
				if (typeof globalThis.__background_args !== "undefined") leftover.push("__background_args");
				return e.json(200, { vmId: __vmId(), leftover: leftover });
			});
		`},
		init: func(vm *goja.Runtime) {
			id := nextID.Add(1)
			vm.Set("__vmId", func() int64 { return id })
		},
		bindings: map[string]any{
			"__recordStarted": func(id int64) { started <- id },
			"__quickDone":     func() { quickDone <- struct{}{} },
		},
	})

	var loopVM int64
	select {
	case loopVM = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the event loop call to start")
	}

	waitForLog(t, env.logs, "interrupted")
	waitForLog(t, env.logs, "maximum lifetime")
	waitRunningZero(t, env.bg)

	// The same pooled runtime (HooksPoolSize: 1) must still be usable,
	// with no pending interrupt and no leftover package globals.
	rec := serve(t, env.app, "GET", "/check")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var check struct {
		VMID     int64    `json:"vmId"`
		Leftover []string `json:"leftover"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &check); err != nil {
		t.Fatal(err)
	}
	if check.VMID != loopVM {
		t.Fatalf("Expected the pooled runtime id %d, got %d", loopVM, check.VMID)
	}
	if len(check.Leftover) != 0 {
		t.Fatalf("Expected no leftover globals, got %v", check.Leftover)
	}

	// A normal call must stop its timer and not interrupt the runtime later.
	rec = serve(t, env.app, "GET", "/quick")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	select {
	case <-quickDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for quick background call")
	}
	waitRunningZero(t, env.bg)

	time.Sleep(150 * time.Millisecond) // longer than MaxLifetime

	rec = serve(t, env.app, "GET", "/check")
	if rec.Code != 200 {
		t.Fatalf("Expected 200 after timer, got %d: %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &check); err != nil {
		t.Fatal(err)
	}
	if check.VMID != loopVM {
		t.Fatalf("Expected pooled runtime id %d after quick call, got %d", loopVM, check.VMID)
	}
	if len(check.Leftover) != 0 {
		t.Fatalf("Expected no leftover globals, got %v", check.Leftover)
	}
}

func TestErrorsAndPanicsKeepPooledRuntime(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		bindings   map[string]any
		logSubstrs []string
	}{
		{
			name: "js-throw",
			body: `
				$background.run(() => {
					__recordStarted(__vmId());
					throw new Error("background boom");
				});
			`,
			logSubstrs: []string{"background boom"},
		},
		{
			name: "go-panic",
			body: `
				$background.run(() => {
					__recordStarted(__vmId());
					__goPanic();
				});
			`,
			bindings: map[string]any{
				"__goPanic": func() { panic("test_panic") },
			},
			logSubstrs: []string{"panic", "test_panic"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var nextID atomic.Int64
			started := make(chan int64, 1)

			bindings := map[string]any{
				"__recordStarted": func(id int64) { started <- id },
			}
			for k, v := range tc.bindings {
				bindings[k] = v
			}

			env := newEnv(t, envOptions{
				config:   Config{MaxConcurrent: 2, MaxLifetime: 5 * time.Second},
				poolSize: 1,
				hooks: map[string]string{"test.pb.js": tc.body + `
					routerAdd("GET", "/check", (e) => e.json(200, { vmId: __vmId() }));
				`},
				init: func(vm *goja.Runtime) {
					id := nextID.Add(1)
					vm.Set("__vmId", func() int64 { return id })
				},
				bindings: bindings,
			})

			var callVM int64
			select {
			case callVM = <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for the background call to start")
			}

			for _, substr := range tc.logSubstrs {
				waitForLog(t, env.logs, substr)
			}
			waitRunningZero(t, env.bg)

			rec := serve(t, env.app, "GET", "/check")
			if rec.Code != 200 {
				t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
			var check struct {
				VMID int64 `json:"vmId"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &check); err != nil {
				t.Fatal(err)
			}
			if check.VMID != callVM {
				t.Fatalf("Expected the same pooled runtime %d, got %d", callVM, check.VMID)
			}
		})
	}
}

func TestGateDoneOnEveryExit(t *testing.T) {
	var begins atomic.Int64
	var dones atomic.Int64

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 4,
			MaxLifetime:   100 * time.Millisecond,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 2,
		hooks: map[string]string{"test.pb.js": `
			$background.run(() => { /* normal */ });
			$background.run(() => { throw new Error("gate test throw"); });
			$background.run(() => { while (true) {} });
			$background.run(() => { __goPanic(); });
		`},
		bindings: map[string]any{
			"__goPanic": func() { panic("gate test panic") },
		},
	})

	waitFor(t, 3*time.Second, "all gated calls to finish", func() bool {
		return begins.Load() == 4 && dones.Load() == 4 && env.bg.Running() == 0
	})
	if got := begins.Load(); got != 4 {
		t.Fatalf("Expected Gate Begin 4 times, got %d", got)
	}
	if got := dones.Load(); got != 4 {
		t.Fatalf("Expected Gate done 4 times, got %d", got)
	}

	waitForLog(t, env.logs, "gate test throw")
	waitForLog(t, env.logs, "interrupted")
	waitForLog(t, env.logs, "gate test panic")
}

func TestGateVeto(t *testing.T) {
	var begins atomic.Int64
	var dones atomic.Int64
	ran := make(chan struct{}, 1)

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 2,
			MaxLifetime:   5 * time.Second,
			Gate: func() (func(), error) {
				begins.Add(1)
				return nil, errors.New("gate says no")
			},
		},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/veto", (e) => {
				try {
					$background.run(() => {
						__shouldNotRun();
					});
					return e.string(200, "started");
				} catch (err) {
					return e.string(403, err.message);
				}
			});
		`},
		bindings: map[string]any{
			"__shouldNotRun": func() { ran <- struct{}{} },
		},
	})

	rec := serve(t, env.app, "GET", "/veto")
	if rec.Code != 403 {
		t.Fatalf("Expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "gate says no" {
		t.Fatalf("Expected gate error message, got %q", rec.Body.String())
	}
	if got := begins.Load(); got != 1 {
		t.Fatalf("Expected Gate Begin once, got %d", got)
	}
	if got := dones.Load(); got != 0 {
		t.Fatalf("Expected Gate done not called, got %d", got)
	}
	select {
	case <-ran:
		t.Fatal("background function ran despite Gate veto")
	default:
	}
	waitRunningZero(t, env.bg)
}

func TestNonSerialisableData(t *testing.T) {
	var begins atomic.Int64
	ran := make(chan struct{}, 2)

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 2,
			MaxLifetime:   5 * time.Second,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() {}, nil
			},
		},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/cycle", (e) => {
				const data = {};
				data.self = data;
				try {
					$background.run(() => { __shouldNotRun(); }, data);
					return e.string(200, "started");
				} catch (err) {
					return e.string(400, err.message);
				}
			});
			routerAdd("GET", "/function", (e) => {
				try {
					$background.run(() => { __shouldNotRun(); }, () => {});
					return e.string(200, "started");
				} catch (err) {
					return e.string(400, err.message);
				}
			});
		`},
		bindings: map[string]any{
			"__shouldNotRun": func() { ran <- struct{}{} },
		},
	})

	for _, path := range []string{"/cycle", "/function"} {
		rec := serve(t, env.app, "GET", path)
		if rec.Code != 400 {
			t.Fatalf("%s: Expected 400, got %d: %s", path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "not JSON-serialisable") {
			t.Fatalf("%s: Expected clear serialisation error, got %q", path, rec.Body.String())
		}
	}

	select {
	case <-ran:
		t.Fatal("background function ran for non-serialisable data")
	default:
	}
	if got := begins.Load(); got != 0 {
		t.Fatalf("Expected Gate not called, got %d", got)
	}
	waitRunningZero(t, env.bg)
}

func TestShutdown(t *testing.T) {
	var nextID atomic.Int64
	started := make(chan int64, 1)

	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 2, MaxLifetime: 5 * time.Second},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			$background.run(() => {
				__recordStarted(__vmId());
				while (true) {}
			});
		`},
		init: func(vm *goja.Runtime) {
			id := nextID.Add(1)
			vm.Set("__vmId", func() int64 { return id })
		},
		bindings: map[string]any{
			"__recordStarted": func(id int64) { started <- id },
		},
	})

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the background call to start")
	}
	if env.bg.Running() != 1 {
		t.Fatalf("Expected Running() == 1, got %d", env.bg.Running())
	}

	event := new(core.TerminateEvent)
	event.App = env.app
	if err := env.app.OnTerminate().Trigger(event, func(e *core.TerminateEvent) error {
		return e.Next()
	}); err != nil {
		t.Fatal(err)
	}

	waitForLog(t, env.logs, "shutting down")
	waitRunningZero(t, env.bg)

	vm := goja.New()
	env.bg.OnInit(vm)
	val, err := vm.RunString(`
		try {
			$background.run(() => {});
			"did not throw";
		} catch (err) {
			err.message;
		}
	`)
	if err != nil {
		t.Fatal(err)
	}
	if got := val.String(); got != "the app is shutting down" {
		t.Fatalf("Expected shutdown error, got %q", got)
	}
}

func TestQueueOrderAndCap(t *testing.T) {
	type enteredCall struct {
		tag     string
		release chan struct{}
	}
	entered := make(chan enteredCall, 3)
	finished := make(chan string, 3)
	unexpected := make(chan struct{}, 1)

	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 1, MaxQueued: 2, MaxLifetime: 5 * time.Second},
		poolSize: 4,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/first", (e) => {
				$background.run((data) => {
					__block(data.tag);
				}, { tag: "first" });
				return e.string(200, "started");
			});
			routerAdd("GET", "/second", (e) => {
				$background.run((data) => {
					__block(data.tag);
				}, { tag: "second" });
				return e.string(200, "started");
			});
			routerAdd("GET", "/third", (e) => {
				$background.run((data) => {
					__block(data.tag);
				}, { tag: "third" });
				return e.string(200, "started");
			});
			routerAdd("GET", "/try", (e) => {
				try {
					$background.run(() => {
						__unexpected();
					});
					return e.string(200, "started");
				} catch (err) {
					return e.string(409, err.message);
				}
			});
		`},
		bindings: map[string]any{
			"__block": func(tag string) {
				release := make(chan struct{})
				entered <- enteredCall{tag: tag, release: release}
				<-release
				finished <- tag
			},
			"__unexpected": func() { unexpected <- struct{}{} },
		},
	})

	start := func(tag string) {
		t.Helper()
		rec := serve(t, env.app, "GET", "/"+tag)
		if rec.Code != 200 {
			t.Fatalf("Expected 200 starting %s, got %d: %s", tag, rec.Code, rec.Body.String())
		}
	}
	nextEntered := func(tag string) enteredCall {
		t.Helper()
		select {
		case call := <-entered:
			if call.tag != tag {
				t.Fatalf("Expected %s to start, got %s", tag, call.tag)
			}
			return call
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s to start", tag)
			return enteredCall{}
		}
	}
	nextFinished := func(tag string) {
		t.Helper()
		select {
		case got := <-finished:
			if got != tag {
				t.Fatalf("Expected %s to finish, got %s", tag, got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s to finish", tag)
		}
	}

	start("first")
	first := nextEntered("first")

	start("second")
	start("third")
	if got := env.bg.Running(); got != 1 {
		t.Fatalf("Expected Running() == 1, got %d", got)
	}
	if got := env.bg.Waiting(); got != 2 {
		t.Fatalf("Expected Waiting() == 2, got %d", got)
	}

	rec := serve(t, env.app, "GET", "/try")
	if rec.Code != 409 {
		t.Fatalf("Expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	expected := "$background.run: 1 background calls are running and 2 are waiting (the limit for this app)"
	if rec.Body.String() != expected {
		t.Fatalf("Expected body %q, got %q", expected, rec.Body.String())
	}
	if got := env.bg.Running(); got != 1 {
		t.Fatalf("Expected Running() == 1 after rejection, got %d", got)
	}
	if got := env.bg.Waiting(); got != 2 {
		t.Fatalf("Expected Waiting() == 2 after rejection, got %d", got)
	}

	close(first.release)
	nextFinished("first")

	second := nextEntered("second")
	if got := env.bg.Running(); got != 1 {
		t.Fatalf("Expected Running() == 1 with second running, got %d", got)
	}
	if got := env.bg.Waiting(); got != 1 {
		t.Fatalf("Expected Waiting() == 1 with third waiting, got %d", got)
	}

	close(second.release)
	nextFinished("second")

	third := nextEntered("third")
	if got := env.bg.Running(); got != 1 {
		t.Fatalf("Expected Running() == 1 with third running, got %d", got)
	}
	if got := env.bg.Waiting(); got != 0 {
		t.Fatalf("Expected Waiting() == 0 with third running, got %d", got)
	}

	close(third.release)
	nextFinished("third")
	waitIdle(t, env.bg)

	select {
	case <-unexpected:
		t.Fatal("rejected queued call ran")
	default:
	}
}

func TestWaitingCallData(t *testing.T) {
	holdEntered := make(chan chan struct{}, 1)
	gotData := make(chan map[string]any, 1)

	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 1, MaxQueued: 1, MaxLifetime: 5 * time.Second},
		poolSize: 2,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/first", (e) => {
				$background.run(() => {
					__hold();
				});
				return e.string(200, "started");
			});
			routerAdd("GET", "/second", (e) => {
				$background.run((data) => {
					__record(data);
				}, { job: { id: "wait-1", nested: { count: 9 } }, active: true });
				return e.string(200, "started");
			});
		`},
		bindings: map[string]any{
			"__hold": func() {
				release := make(chan struct{})
				holdEntered <- release
				<-release
			},
			"__record": func(data map[string]any) { gotData <- data },
		},
	})

	rec := serve(t, env.app, "GET", "/first")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var release chan struct{}
	select {
	case release = <-holdEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first call to start")
	}

	rec = serve(t, env.app, "GET", "/second")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := env.bg.Waiting(); got != 1 {
		t.Fatalf("Expected Waiting() == 1, got %d", got)
	}

	close(release)
	var data map[string]any
	select {
	case data = <-gotData:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for queued call data")
	}

	job, ok := data["job"].(map[string]any)
	if !ok {
		t.Fatalf("Expected nested job object, got %#v", data)
	}
	if job["id"] != "wait-1" {
		t.Fatalf("Expected job.id wait-1, got %#v", job["id"])
	}
	nested, ok := job["nested"].(map[string]any)
	if !ok {
		t.Fatalf("Expected nested.nested object, got %#v", job)
	}
	if n, ok := numberToInt64(nested["count"]); !ok || n != 9 {
		t.Fatalf("Expected nested.count 9, got %#v", nested["count"])
	}
	if data["active"] != true {
		t.Fatalf("Expected active true, got %#v", data["active"])
	}
	waitIdle(t, env.bg)
}

func TestGateForWaitingCalls(t *testing.T) {
	var begins atomic.Int64
	var dones atomic.Int64
	holdEntered := make(chan chan struct{}, 1)

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxQueued:     3,
			MaxLifetime:   200 * time.Millisecond,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 2,
		hooks: map[string]string{"test.pb.js": `
			$background.run(() => { __hold(); });
			$background.run(() => { /* queued normal */ });
			$background.run(() => { throw new Error("queued gate test throw"); });
			$background.run(() => { while (true) {} });
		`},
		bindings: map[string]any{
			"__hold": func() {
				release := make(chan struct{})
				holdEntered <- release
				<-release
			},
		},
	})

	waitFor(t, 3*time.Second, "all calls accepted and queued", func() bool {
		return begins.Load() == 4 && env.bg.Running() == 1 && env.bg.Waiting() == 3
	})
	if got := dones.Load(); got != 0 {
		t.Fatalf("Expected Gate done not called before calls end, got %d", got)
	}

	var release chan struct{}
	select {
	case release = <-holdEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first call to start")
	}
	close(release)

	waitFor(t, 3*time.Second, "all gated queued calls to finish", func() bool {
		return dones.Load() == 4 && env.bg.Running() == 0 && env.bg.Waiting() == 0
	})
	if got := begins.Load(); got != 4 {
		t.Fatalf("Expected Gate called 4 times, got %d", got)
	}
	if got := dones.Load(); got != 4 {
		t.Fatalf("Expected Gate done 4 times, got %d", got)
	}

	waitForLog(t, env.logs, "queued gate test throw")
	waitForLog(t, env.logs, "maximum lifetime")
}

func TestGateVetoForWaitingCall(t *testing.T) {
	var gateCalls atomic.Int64
	var dones atomic.Int64
	entered := make(chan chan struct{}, 2)
	unexpected := make(chan struct{}, 1)

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxQueued:     1,
			MaxLifetime:   5 * time.Second,
			Gate: func() (func(), error) {
				if gateCalls.Add(1) == 2 {
					return nil, errors.New("queue gate says no")
				}
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 2,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/hold", (e) => {
				$background.run(() => {
					__hold();
				});
				return e.string(200, "started");
			});
			routerAdd("GET", "/veto", (e) => {
				try {
					$background.run(() => {
						__shouldNotRun();
					});
					return e.string(200, "started");
				} catch (err) {
					return e.string(409, err.message);
				}
			});
		`},
		bindings: map[string]any{
			"__hold": func() {
				release := make(chan struct{})
				entered <- release
				<-release
			},
			"__shouldNotRun": func() { unexpected <- struct{}{} },
		},
	})

	rec := serve(t, env.app, "GET", "/hold")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var releaseFirst chan struct{}
	select {
	case releaseFirst = <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first call to start")
	}

	rec = serve(t, env.app, "GET", "/veto")
	if rec.Code != 409 {
		t.Fatalf("Expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "queue gate says no" {
		t.Fatalf("Expected gate error message, got %q", rec.Body.String())
	}
	if got := env.bg.Waiting(); got != 0 {
		t.Fatalf("Expected rejected veto not to change Waiting(), got %d", got)
	}
	if got := env.bg.Running(); got != 1 {
		t.Fatalf("Expected Running() == 1, got %d", got)
	}
	if got := dones.Load(); got != 0 {
		t.Fatalf("Expected Gate done not called for veto, got %d", got)
	}

	rec = serve(t, env.app, "GET", "/hold")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := env.bg.Waiting(); got != 1 {
		t.Fatalf("Expected queue still usable, Waiting() == 1, got %d", got)
	}

	close(releaseFirst)
	var releaseSecond chan struct{}
	select {
	case releaseSecond = <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second call to start")
	}
	close(releaseSecond)

	waitIdle(t, env.bg)
	waitFor(t, 3*time.Second, "gated calls to redeem done", func() bool {
		return dones.Load() == 2
	})
	if got := gateCalls.Load(); got != 3 {
		t.Fatalf("Expected Gate called 3 times, got %d", got)
	}
	select {
	case <-unexpected:
		t.Fatal("vetoed call ran")
	default:
	}
}

func TestQueuedLifetimeCountsFromStart(t *testing.T) {
	secondDone := make(chan struct{}, 1)

	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 1, MaxQueued: 1, MaxLifetime: 150 * time.Millisecond},
		poolSize: 2,
		hooks: map[string]string{"test.pb.js": `
			$background.run(function firstWaiter() {
				__hold300();
			});
			$background.run(function secondWaiter() {
				__sleep50();
				__secondDone();
			});
		`},
		bindings: map[string]any{
			"__hold300":    func() { time.Sleep(300 * time.Millisecond) },
			"__sleep50":    func() { time.Sleep(50 * time.Millisecond) },
			"__secondDone": func() { secondDone <- struct{}{} },
		},
	})

	select {
	case <-secondDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for the queued call to complete")
	}
	waitIdle(t, env.bg)
	if strings.Contains(env.logs.String(), "secondWaiter") {
		t.Fatalf("Expected queued call lifetime to start when it runs, got logs %q", env.logs.String())
	}
}

func TestShutdownDropsWaitingCalls(t *testing.T) {
	var begins atomic.Int64
	var dones atomic.Int64
	firstStarted := make(chan struct{}, 1)
	unexpected := make(chan string, 2)

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxQueued:     2,
			MaxLifetime:   5 * time.Second,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			$background.run(() => {
				__firstStarted();
				while (true) {}
			});
			$background.run(function droppedSecond() {
				__queuedRan("second");
			});
			$background.run(function droppedThird() {
				__queuedRan("third");
			});
		`},
		bindings: map[string]any{
			"__firstStarted": func() { firstStarted <- struct{}{} },
			"__queuedRan":    func(tag string) { unexpected <- tag },
		},
	})

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first call to start")
	}
	waitFor(t, 2*time.Second, "two waiting calls", func() bool {
		return env.bg.Running() == 1 && env.bg.Waiting() == 2 && begins.Load() == 3
	})
	if got := dones.Load(); got != 0 {
		t.Fatalf("Expected no Gate done before shutdown, got %d", got)
	}

	event := new(core.TerminateEvent)
	event.App = env.app
	if err := env.app.OnTerminate().Trigger(event, func(e *core.TerminateEvent) error {
		return e.Next()
	}); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 3*time.Second, "waiting calls to be logged as dropped", func() bool {
		return strings.Count(env.logs.String(), "background call dropped at shutdown before it started") == 2
	})
	waitFor(t, 3*time.Second, "all calls ended and queue drained", func() bool {
		return dones.Load() == 3 && env.bg.Running() == 0 && env.bg.Waiting() == 0
	})

	logs := env.logs.String()
	if !strings.Contains(logs, "level=WARN") {
		t.Fatalf("Expected dropped waiting calls to be logged at warn level, got %q", logs)
	}
	if !strings.Contains(logs, "droppedSecond") || !strings.Contains(logs, "droppedThird") {
		t.Fatalf("Expected dropped waiting call labels in logs, got %q", logs)
	}
	if got := strings.Count(logs, "background call dropped at shutdown before it started"); got != 2 {
		t.Fatalf("Expected two drop log lines, got %d in %q", got, logs)
	}
	if got := begins.Load(); got != 3 {
		t.Fatalf("Expected Gate called 3 times, got %d", got)
	}
	if got := dones.Load(); got != 3 {
		t.Fatalf("Expected Gate done 3 times, got %d", got)
	}
	select {
	case tag := <-unexpected:
		t.Fatalf("waiting call %s ran after shutdown", tag)
	default:
	}
}

func TestQueueContinuesAfterThrowAndPanic(t *testing.T) {
	firstEntered := make(chan struct{}, 1)
	secondEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	releaseSecond := make(chan struct{})
	lastRan := make(chan struct{}, 1)

	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 1, MaxQueued: 2, MaxLifetime: 5 * time.Second},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			$background.run(() => {
				__waitFirst();
				throw new Error("queue throw boom");
			});
			$background.run(() => {
				__waitSecond();
				__goPanic();
			});
			$background.run(() => {
				__lastRan();
			});
		`},
		bindings: map[string]any{
			"__waitFirst": func() {
				firstEntered <- struct{}{}
				<-releaseFirst
			},
			"__waitSecond": func() {
				secondEntered <- struct{}{}
				<-releaseSecond
			},
			"__goPanic": func() { panic("queue test panic") },
			"__lastRan": func() { lastRan <- struct{}{} },
		},
	})

	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first call to start")
	}
	waitFor(t, 2*time.Second, "two waiting calls", func() bool {
		return env.bg.Running() == 1 && env.bg.Waiting() == 2
	})

	close(releaseFirst)
	select {
	case <-secondEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second call after throw")
	}
	waitFor(t, 2*time.Second, "one waiting call", func() bool {
		return env.bg.Running() == 1 && env.bg.Waiting() == 1
	})

	close(releaseSecond)
	select {
	case <-lastRan:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for third call after panic")
	}
	waitIdle(t, env.bg)

	waitForLog(t, env.logs, "queue throw boom")
	waitForLog(t, env.logs, "queue test panic")
}
