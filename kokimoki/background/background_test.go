package background

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
	"weak"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/jsvm"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"github.com/dop251/goja"
	"github.com/dop251/goja/parser"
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
	setup    func(bg *Background)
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
	if opts.setup != nil {
		opts.setup(bg)
	}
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
	quickDone := make(chan int64, 1)

	var (
		bgRef           *Background
		baselineVM      int64
		baselineGlobals []string
	)
	snapshot := func(vm *goja.Runtime) (int64, []string, error) {
		v, err := vm.RunString(`JSON.stringify({ vmId: __vmId(), globals: Object.getOwnPropertyNames(globalThis).sort() })`)
		if err != nil {
			return 0, nil, err
		}
		var out struct {
			VMID    int64    `json:"vmId"`
			Globals []string `json:"globals"`
		}
		if err := json.Unmarshal([]byte(v.String()), &out); err != nil {
			return 0, nil, err
		}
		return out.VMID, out.Globals, nil
	}

	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 1, MaxQueued: 1, MaxLifetime: 100 * time.Millisecond},
		poolSize: 1,
		setup: func(bg *Background) {
			bgRef = bg
		},
		hooks: map[string]string{"test.pb.js": `
			__captureBaseline();
			$background.run(function loopCall() {
				__recordStarted(__vmId());
				while (true) {}
			});
			$background.run(function quickCall() {
				__quickDone(__vmId());
			});
		`},
		init: func(vm *goja.Runtime) {
			id := nextID.Add(1)
			vm.Set("__vmId", func() int64 { return id })
		},
		bindings: map[string]any{
			"__captureBaseline": func() {
				if err := bgRef.run(func(vm *goja.Runtime) error {
					var err error
					baselineVM, baselineGlobals, err = snapshot(vm)
					return err
				}); err != nil {
					panic(err)
				}
			},
			"__recordStarted": func(id int64) { started <- id },
			"__quickDone":     func(id int64) { quickDone <- id },
		},
	})

	var loopVM int64
	select {
	case loopVM = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the event loop call to start")
	}
	if baselineVM != loopVM {
		t.Fatalf("Expected baseline snapshot on pooled runtime %d, got %d", loopVM, baselineVM)
	}
	hasIntrinsicsProperty := false
	for _, name := range baselineGlobals {
		if name == runtimeIntrinsicsProperty {
			hasIntrinsicsProperty = true
			break
		}
	}
	if !hasIntrinsicsProperty {
		t.Fatalf("Expected %q in the global own property names baseline, got %v", runtimeIntrinsicsProperty, baselineGlobals)
	}
	var intrinsicsEnumerable bool
	if err := bgRef.run(func(vm *goja.Runtime) error {
		v, err := vm.RunString(`Object.prototype.propertyIsEnumerable.call(globalThis, "` + runtimeIntrinsicsProperty + `")`)
		if err != nil {
			return err
		}
		intrinsicsEnumerable = v.ToBoolean()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if intrinsicsEnumerable {
		t.Fatalf("Expected %q to be non-enumerable", runtimeIntrinsicsProperty)
	}

	waitForLog(t, env.logs, "interrupted")
	waitForLog(t, env.logs, "maximum lifetime")
	waitRunningZero(t, env.bg)

	// The same pooled runtime (HooksPoolSize: 1) runs the queued quick call
	// and must still be usable, with no pending interrupt and no package
	// globals left behind.
	var quickVM int64
	select {
	case quickVM = <-quickDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for quick background call")
	}
	waitIdle(t, env.bg)
	if quickVM != loopVM {
		t.Fatalf("Expected quick call on the same pooled runtime %d, got %d", loopVM, quickVM)
	}

	time.Sleep(150 * time.Millisecond) // longer than MaxLifetime

	var (
		afterVM     int64
		afterGlobal []string
	)
	if err := bgRef.run(func(vm *goja.Runtime) error {
		var err error
		afterVM, afterGlobal, err = snapshot(vm)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if afterVM != loopVM {
		t.Fatalf("Expected the pooled runtime id %d to be reusable, got %d", loopVM, afterVM)
	}
	if !reflect.DeepEqual(afterGlobal, baselineGlobals) {
		t.Fatalf("Expected the same global own property names before and after on the pooled runtime:\nbefore=%v\nafter=%v", baselineGlobals, afterGlobal)
	}
}

func TestErrorsAndPanicsKeepPooledRuntime(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		bindings   map[string]any
		logSubstrs []string
		lifetime   time.Duration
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
		{
			name: "thrown-toString-throws",
			body: `
				$background.run(() => {
					__recordStarted(__vmId());
					var e = { toString() { throw e; } };
					throw e;
				});
			`,
			logSubstrs: []string{fallbackErrorText},
		},
		{
			name: "thrown-toString-non-string",
			body: `
				$background.run(() => {
					__recordStarted(__vmId());
					throw { toString() { return 42; } };
				});
			`,
			logSubstrs: []string{"error=42"},
		},
		{
			name: "thrown-toString-returns-object",
			body: `
				$background.run(() => {
					__recordStarted(__vmId());
					throw { toString() { return {}; } };
				});
			`,
			logSubstrs: []string{fallbackErrorText},
		},
		{
			name: "thrown-null",
			body: `
				$background.run(() => {
					__recordStarted(__vmId());
					throw null;
				});
			`,
			logSubstrs: []string{"error=null"},
		},
		{
			name: "thrown-undefined",
			body: `
				$background.run(() => {
					__recordStarted(__vmId());
					throw undefined;
				});
			`,
			logSubstrs: []string{"undefined at"},
		},
		{
			name: "thrown-number",
			body: `
				$background.run(() => {
					__recordStarted(__vmId());
					throw 42;
				});
			`,
			logSubstrs: []string{"error=42"},
		},
		{
			name: "thrown-symbol",
			body: `
				$background.run(() => {
					__recordStarted(__vmId());
					throw Symbol("sym");
				});
			`,
			logSubstrs: []string{"error=sym"},
		},
		{
			name: "thrown-toString-loop",
			body: `
				$background.run(() => {
					__recordStarted(__vmId());
					throw { toString() { for (;;) {} } };
				});
			`,
			logSubstrs: []string{"maximum lifetime", fallbackErrorText},
			lifetime:   100 * time.Millisecond,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var nextID atomic.Int64
			var begins, dones atomic.Int64
			started := make(chan int64, 1)

			bindings := map[string]any{
				"__recordStarted": func(id int64) { started <- id },
			}
			for k, v := range tc.bindings {
				bindings[k] = v
			}
			lifetime := tc.lifetime
			if lifetime <= 0 {
				lifetime = 5 * time.Second
			}

			env := newEnv(t, envOptions{
				config: Config{
					MaxConcurrent: 2,
					MaxLifetime:   lifetime,
					Gate: func() (func(), error) {
						begins.Add(1)
						return func() { dones.Add(1) }, nil
					},
				},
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
			waitFor(t, 3*time.Second, "call to finish and gate done", func() bool {
				return env.bg.Running() == 0 && begins.Load() == 1 && dones.Load() == 1
			})
			if got := begins.Load(); got != 1 {
				t.Fatalf("Expected Gate called once, got %d", got)
			}
			if got := dones.Load(); got != 1 {
				t.Fatalf("Expected Gate done once, got %d", got)
			}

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

func TestHostileThrownValueDoesNotCrashOrLoseRuntime(t *testing.T) {
	var nextID atomic.Int64
	started := make(chan int64, 2)
	var begins, dones atomic.Int64

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxQueued:     1,
			MaxLifetime:   5 * time.Second,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			$background.run(function hostileFirst() {
				__recordStarted(__vmId());
				var e = { toString() { throw e; } };
				throw e;
			});
			$background.run(function nextCall() {
				__recordStarted(__vmId());
			});
			routerAdd("GET", "/check", (e) => e.json(200, { vmId: __vmId() }));
		`},
		init: func(vm *goja.Runtime) {
			id := nextID.Add(1)
			vm.Set("__vmId", func() int64 { return id })
		},
		bindings: map[string]any{
			"__recordStarted": func(id int64) { started <- id },
		},
	})

	var firstVM, secondVM int64
	for i := 0; i < 2; i++ {
		select {
		case id := <-started:
			if i == 0 {
				firstVM = id
			} else {
				secondVM = id
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for background call %d to start", i+1)
		}
	}
	if firstVM != secondVM {
		t.Fatalf("Expected the same pooled runtime to serve the next call, got %d then %d", firstVM, secondVM)
	}

	waitForLog(t, env.logs, fallbackErrorText)
	waitForLog(t, env.logs, "background call failed")
	waitFor(t, 3*time.Second, "both calls to finish and gate done", func() bool {
		return env.bg.Running() == 0 && env.bg.Waiting() == 0 &&
			begins.Load() == 2 && dones.Load() == 2
	})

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
	if check.VMID != firstVM {
		t.Fatalf("Expected pooled runtime %d after hostile throw, got %d", firstVM, check.VMID)
	}
}

func TestSourceInjectionIgnoredAndTimerCoversCall(t *testing.T) {
	var nextID atomic.Int64
	started := make(chan int64, 1)
	marks := make(chan string, 1)
	var begins, dones atomic.Int64

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxLifetime:   100 * time.Millisecond,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			var f = function injectedTarget() {
				__recordStarted(__vmId());
				while (true) {}
			};
			f.toString = () => "function(){}); __mark('toplevel'); for(;;){} (function(){}";
			$background.run(f);
			routerAdd("GET", "/check", (e) => e.json(200, { vmId: __vmId() }));
		`},
		init: func(vm *goja.Runtime) {
			id := nextID.Add(1)
			vm.Set("__vmId", func() int64 { return id })
		},
		bindings: map[string]any{
			"__recordStarted": func(id int64) { started <- id },
			"__mark":          func(s string) { marks <- s },
		},
	})

	var callVM int64
	select {
	case callVM = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the background call to start")
	}
	select {
	case mark := <-marks:
		t.Fatalf("own toString injection ran in the executor: %q", mark)
	default:
	}

	waitForLog(t, env.logs, "maximum lifetime")
	waitFor(t, 3*time.Second, "call to finish and gate done", func() bool {
		return env.bg.Running() == 0 && begins.Load() == 1 && dones.Load() == 1
	})

	rec := serve(t, env.app, "GET", "/check")
	if rec.Code != 200 {
		t.Fatalf("Expected 200 after interrupted call, got %d: %s", rec.Code, rec.Body.String())
	}
	var check struct {
		VMID int64 `json:"vmId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &check); err != nil {
		t.Fatal(err)
	}
	if check.VMID != callVM {
		t.Fatalf("Expected pooled runtime %d, got %d", callVM, check.VMID)
	}
}

func TestJSONParseAndStringifyOverridesIgnored(t *testing.T) {
	var nextID atomic.Int64
	parseMarks := make(chan string, 1)
	stringifyMarks := make(chan string, 1)
	dataOk := make(chan struct{}, 1)
	dataOk2 := make(chan bool, 1)
	var begins, dones atomic.Int64

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxQueued:     1,
			MaxLifetime:   100 * time.Millisecond,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": fmt.Sprintf(`
			$background.run(() => {
				JSON.parse = function() { __markParse('parse'); for (;;) {} };
			});
			$background.run((d) => {
				if (!d || d.a !== 1) { throw new Error("bad data"); }
				__dataOk();
				while (true) {}
			}, { a: 1 });
			routerAdd("GET", "/check", (e) => e.json(200, { vmId: __vmId() }));
			routerAdd("GET", "/stringify", (e) => {
				JSON.stringify = function() { __markStringify('stringify'); throw new Error('overridden'); };
				try {
					$background.run((d) => { __dataOk2(!!(d && d.ok)); }, { ok: true });
					return e.string(200, "ok");
				} catch (err) {
					return e.string(400, err.message);
				}
			});
		`)},
		init: func(vm *goja.Runtime) {
			id := nextID.Add(1)
			vm.Set("__vmId", func() int64 { return id })
		},
		bindings: map[string]any{
			"__markParse":     func(s string) { parseMarks <- s },
			"__markStringify": func(s string) { stringifyMarks <- s },
			"__dataOk":        func() { dataOk <- struct{}{} },
			"__dataOk2":       func(ok bool) { dataOk2 <- ok },
		},
	})

	select {
	case <-dataOk:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for data call")
	}
	select {
	case mark := <-parseMarks:
		t.Fatalf("replaced JSON.parse ran: %q", mark)
	default:
	}

	waitForLog(t, env.logs, "maximum lifetime")
	waitFor(t, 3*time.Second, "both initial calls to finish and gate done", func() bool {
		return env.bg.Running() == 0 && env.bg.Waiting() == 0 &&
			begins.Load() == 2 && dones.Load() == 2
	})

	rec := serve(t, env.app, "GET", "/check")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = serve(t, env.app, "GET", "/stringify")
	if rec.Code != 200 {
		t.Fatalf("Expected 200 with replaced JSON.stringify, got %d: %s", rec.Code, rec.Body.String())
	}
	select {
	case mark := <-stringifyMarks:
		t.Fatalf("replaced JSON.stringify ran: %q", mark)
	default:
	}
	select {
	case ok := <-dataOk2:
		if !ok {
			t.Fatal("Expected data from captured JSON.stringify")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stringify data call")
	}
	waitFor(t, 3*time.Second, "stringify call to finish and gate done", func() bool {
		return env.bg.Running() == 0 && begins.Load() == 3 && dones.Load() == 3
	})
}

func TestAsyncAndGeneratorRefused(t *testing.T) {
	var begins atomic.Int64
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
			routerAdd("GET", "/refuse", (e) => {
				const cases = [
					["asyncArrow", async () => {}],
					["asyncFunction", async function() {}],
					["generator", function*() {}],
					["nestedAwait", function() { (async function() { await 1; })(); }],
				];
				const out = [];
				for (const [name, fn] of cases) {
					try {
						$background.run(fn);
						out.push(name + ":accepted");
					} catch (err) {
						out.push(name + ":" + err.message);
					}
				}
				return e.json(200, out);
			});
		`},
	})

	rec := serve(t, env.app, "GET", "/refuse")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var got []string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	names := []string{"asyncArrow", "asyncFunction", "generator", "nestedAwait"}
	if len(got) != len(names) {
		t.Fatalf("Expected %d results, got %v", len(names), got)
	}
	for i, name := range names {
		want := name + ":" + asyncNotSupportedMessage
		if got[i] != want {
			t.Fatalf("Expected %q, got %q", want, got[i])
		}
	}
	if begins.Load() != 0 {
		t.Fatalf("Expected no accepted calls, got Gate called %d times", begins.Load())
	}
	if env.bg.Running() != 0 {
		t.Fatalf("Expected Running() == 0, got %d", env.bg.Running())
	}
}

func TestReturnedThenableLoggedAtError(t *testing.T) {
	var begins, dones atomic.Int64
	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 2,
			MaxLifetime:   5 * time.Second,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 2,
		hooks: map[string]string{"test.pb.js": `
			$background.run(function returnsPromise() {
				return Promise.resolve(123);
			});
			$background.run(function returnsThenable() {
				return { then() {} };
			});
		`},
	})

	waitFor(t, 3*time.Second, "both calls to finish and gate done", func() bool {
		return env.bg.Running() == 0 && env.bg.Waiting() == 0 &&
			begins.Load() == 2 && dones.Load() == 2
	})
	waitForLog(t, env.logs, promiseResultMessage)
	waitFor(t, 3*time.Second, "both promise warnings logged", func() bool {
		return strings.Count(env.logs.String(), promiseResultMessage) == 2
	})
	logs := env.logs.String()
	if !strings.Contains(logs, "level=ERROR") {
		t.Fatalf("Expected promise warning at error level, got %q", logs)
	}
}

func TestShutdownInterruptAfterAttachNotCleared(t *testing.T) {
	var once sync.Once
	var begins, dones atomic.Int64
	ran := make(chan struct{}, 1)

	start := time.Now()
	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxLifetime:   800 * time.Millisecond,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 1,
		setup: func(bg *Background) {
			bg.afterAttachForTest = func() {
				once.Do(func() { bg.shutdown() })
			}
		},
		hooks: map[string]string{"test.pb.js": `
			$background.run(function shouldBeInterrupted() {
				__ran();
				while (true) {}
			});
			routerAdd("GET", "/check", (e) => e.string(200, "ok"));
		`},
		bindings: map[string]any{
			"__ran": func() { ran <- struct{}{} },
		},
	})

	waitFor(t, 400*time.Millisecond, "shutdown to end the call promptly", func() bool {
		return env.bg.Running() == 0 && begins.Load() == 1 && dones.Load() == 1
	})
	if elapsed := time.Since(start); elapsed >= 400*time.Millisecond {
		t.Fatalf("call was not interrupted promptly after attach: %s", elapsed)
	}
	waitForLog(t, env.logs, "shutting down")
	if strings.Contains(env.logs.String(), "maximum lifetime") {
		t.Fatalf("Expected shutdown interrupt, got lifetime timeout: %q", env.logs.String())
	}
	select {
	case <-ran:
		t.Fatal("background function ran despite shutdown interrupt")
	default:
	}
	rec := serve(t, env.app, "GET", "/check")
	if rec.Code != 200 {
		t.Fatalf("Expected pooled runtime usable, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPendingIdleInterruptClearedOnAttach(t *testing.T) {
	env := newEnv(t, envOptions{})
	var begins, dones atomic.Int64
	b := New(env.app, Config{
		MaxConcurrent: 1,
		MaxLifetime:   5 * time.Second,
		Gate: func() (func(), error) {
			begins.Add(1)
			return func() { dones.Add(1) }, nil
		},
	})
	vm := goja.New()
	b.OnInit(vm)
	ran := make(chan struct{}, 1)
	vm.Set("__ran", func() { ran <- struct{}{} })
	start := make(chan struct{})
	b.OnExecutors(func(call func(vm *goja.Runtime) error) error {
		<-start
		vm.Interrupt("stale idle interrupt")
		return call(vm)
	})
	if _, err := vm.RunString(`$background.run(function() { __ran(); });`); err != nil {
		t.Fatal(err)
	}
	close(start)

	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for call after pending idle interrupt")
	}
	waitFor(t, 3*time.Second, "call to finish and gate done", func() bool {
		return b.Running() == 0 && begins.Load() == 1 && dones.Load() == 1
	})
}

func TestFailedRestartReenablesAcceptance(t *testing.T) {
	var begins, dones atomic.Int64
	firstStarted := make(chan struct{}, 1)
	secondRan := make(chan struct{}, 1)
	afterRan := make(chan struct{}, 1)

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxQueued:     1,
			MaxLifetime:   5 * time.Second,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			$background.run(function first() {
				__firstStarted();
				while (true) {}
			});
			$background.run(function second() {
				__secondRan();
			});
		`},
		bindings: map[string]any{
			"__firstStarted": func() { firstStarted <- struct{}{} },
			"__secondRan":    func() { secondRan <- struct{}{} },
			"__afterRan":     func() { afterRan <- struct{}{} },
		},
	})

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first call to start")
	}
	waitFor(t, 2*time.Second, "running and waiting calls accepted", func() bool {
		return env.bg.Running() == 1 && env.bg.Waiting() == 1 && begins.Load() == 2
	})

	terminateEvent := new(core.TerminateEvent)
	terminateEvent.App = env.app
	terminateEvent.IsRestart = true
	if err := env.app.OnTerminate().Trigger(terminateEvent, func(e *core.TerminateEvent) error {
		return e.Next()
	}); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 3*time.Second, "restart terminate to interrupt and drop calls", func() bool {
		return env.bg.Running() == 0 && env.bg.Waiting() == 0 && dones.Load() == 2
	})
	waitForLog(t, env.logs, "background call dropped at shutdown before it started")
	select {
	case <-secondRan:
		t.Fatal("queued call ran after restart terminate")
	default:
	}

	caller := goja.New()
	env.bg.OnInit(caller)
	val, err := caller.RunString(`
		try {
			$background.run(() => {});
			"accepted";
		} catch (err) {
			err.message;
		}
	`)
	if err != nil {
		t.Fatal(err)
	}
	if got := val.String(); got != shutdownError {
		t.Fatalf("Expected shutdown error after restart terminate, got %q", got)
	}

	bootstrapEvent := new(core.BootstrapEvent)
	bootstrapEvent.App = env.app
	if err := env.app.OnBootstrap().Trigger(bootstrapEvent, func(e *core.BootstrapEvent) error {
		return e.Next()
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := caller.RunString(`$background.run(function afterRestart() { __afterRan(); });`); err != nil {
		t.Fatalf("Expected acceptance after failed restart bootstrap, got %v", err)
	}
	select {
	case <-afterRan:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for call after restart bootstrap")
	}
	waitFor(t, 3*time.Second, "call after restart to finish", func() bool {
		return env.bg.Running() == 0 && env.bg.Waiting() == 0 &&
			begins.Load() == 3 && dones.Load() == 3
	})
}

func TestConfigSizeDefaults(t *testing.T) {
	env := newEnv(t, envOptions{
		config: Config{MaxDataBytes: -1, MaxSourceBytes: 0},
	})
	if env.bg.cfg.MaxDataBytes != defaultMaxDataBytes {
		t.Fatalf("Expected default MaxDataBytes %d, got %d", defaultMaxDataBytes, env.bg.cfg.MaxDataBytes)
	}
	if env.bg.cfg.MaxSourceBytes != defaultMaxSourceBytes {
		t.Fatalf("Expected default MaxSourceBytes %d, got %d", defaultMaxSourceBytes, env.bg.cfg.MaxSourceBytes)
	}
}

func TestDataSizeCap(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		var begins atomic.Int64
		ran := make(chan struct{}, 1)
		env := newEnv(t, envOptions{
			config: Config{
				MaxConcurrent: 1,
				MaxLifetime:   5 * time.Second,
				MaxDataBytes:  128,
				Gate: func() (func(), error) {
					begins.Add(1)
					return func() {}, nil
				},
			},
			poolSize: 1,
			hooks: map[string]string{"test.pb.js": `
				routerAdd("GET", "/big", (e) => {
					try {
						$background.run(() => { __ran(); }, { blob: "x".repeat(200) });
						return e.string(200, "accepted");
					} catch (err) {
						return e.json(400, { msg: err.message });
					}
				});
			`},
			bindings: map[string]any{
				"__ran": func() { ran <- struct{}{} },
			},
		})
		rec := serve(t, env.app, "GET", "/big")
		if rec.Code != 400 {
			t.Fatalf("Expected 400, got %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Msg string `json:"msg"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]string{"blob": strings.Repeat("x", 200)})
		wantSize := fmt.Sprintf("(%d bytes; limit is 128 bytes)", len(raw))
		if !strings.Contains(out.Msg, "data is too large") || !strings.Contains(out.Msg, wantSize) {
			t.Fatalf("Expected size and limit in %q (want %q)", out.Msg, wantSize)
		}
		if begins.Load() != 0 {
			t.Fatalf("Expected Gate not called, got %d", begins.Load())
		}
		select {
		case <-ran:
			t.Fatal("call ran despite oversized data")
		default:
		}
	})

	t.Run("default", func(t *testing.T) {
		env := newEnv(t, envOptions{
			config:   Config{MaxConcurrent: 1, MaxLifetime: 5 * time.Second},
			poolSize: 1,
			hooks: map[string]string{"test.pb.js": fmt.Sprintf(`
				routerAdd("GET", "/big", (e) => {
					try {
						$background.run(() => {}, "x".repeat(%d));
						return e.string(200, "accepted");
					} catch (err) {
						return e.json(400, { msg: err.message });
					}
				});
			`, defaultMaxDataBytes+1)},
		})
		rec := serve(t, env.app, "GET", "/big")
		if rec.Code != 400 {
			t.Fatalf("Expected 400, got %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Msg string `json:"msg"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		wantSize := fmt.Sprintf("(%d bytes; limit is %d bytes)", defaultMaxDataBytes+3, defaultMaxDataBytes)
		if !strings.Contains(out.Msg, "data is too large") || !strings.Contains(out.Msg, wantSize) {
			t.Fatalf("Expected default size and limit in %q (want %q)", out.Msg, wantSize)
		}
	})
}

func TestSourceSizeCap(t *testing.T) {
	var begins atomic.Int64
	ran := make(chan struct{}, 1)
	fnSource := fmt.Sprintf("function big() { return \"%s\"; }", strings.Repeat("x", 80))
	hook := fmt.Sprintf(`
		routerAdd("GET", "/big", (e) => {
			try {
				$background.run(%s);
				return e.string(200, "accepted");
			} catch (err) {
				return e.json(400, { msg: err.message });
			}
		});
	`, fnSource)
	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent:  1,
			MaxLifetime:    5 * time.Second,
			MaxSourceBytes: 64,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() {}, nil
			},
		},
		poolSize: 1,
		hooks:    map[string]string{"test.pb.js": hook},
		bindings: map[string]any{
			"__ran": func() { ran <- struct{}{} },
		},
	})
	rec := serve(t, env.app, "GET", "/big")
	if rec.Code != 400 {
		t.Fatalf("Expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Msg string `json:"msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("(%d bytes; limit is 64 bytes)", len(fnSource))
	if !strings.Contains(out.Msg, "function source is too large") || !strings.Contains(out.Msg, want) {
		t.Fatalf("Expected source size and limit in %q (want %q)", out.Msg, want)
	}
	if begins.Load() != 0 {
		t.Fatalf("Expected Gate not called, got %d", begins.Load())
	}
	select {
	case <-ran:
		t.Fatal("call ran despite oversized source")
	default:
	}
}

func TestFunctionSourceValidation(t *testing.T) {
	bad := []struct {
		name      string
		source    string
		wantAsync bool
	}{
		{"multiple-statements", "function(){}); for(;;){} (function(){}", false},
		{"non-function", "1 + 2", false},
		{"async-arrow", "async () => {}", true},
		{"async-function", "async function() {}", true},
		{"generator", "function*() {}", true},
		{"nested-await", "function() { (async function() { await 1; })(); }", true},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			prg, err := parser.ParseFile(nil, scriptName, "("+tc.source+")", 0)
			if err != nil {
				// A syntax error is already refused as invalid source.
				return
			}
			err = validateBackgroundFunction(prg)
			if err == nil {
				t.Fatalf("Expected source %q to be refused", tc.source)
			}
			if tc.wantAsync && err.Error() != asyncNotSupportedMessage {
				t.Fatalf("Expected async refusal, got %q", err.Error())
			}
		})
	}
	good := "function() { return 1; }"
	prg, err := parser.ParseFile(nil, scriptName, "("+good+")", 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateBackgroundFunction(prg); err != nil {
		t.Fatalf("Expected %q accepted, got %v", good, err)
	}
}

func TestNativeBoundAndMalformedFunctionsRefusedInCaller(t *testing.T) {
	env := newEnv(t, envOptions{
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/refuse", (e) => {
				const out = [];
				const bound = (function() {}).bind(null);
				try { $background.run(bound); out.push("bound:accepted"); }
				catch (err) { out.push("bound:" + err.message); }
				try { $background.run(__nativeFn); out.push("native:accepted"); }
				catch (err) { out.push("native:" + err.message); }
				const obj = { method() {} };
				try { $background.run(obj.method); out.push("method:accepted"); }
				catch (err) { out.push("method:" + err.message); }
				return e.json(200, out);
			});
		`},
		bindings: map[string]any{
			"__nativeFn": func() {},
		},
	})
	rec := serve(t, env.app, "GET", "/refuse")
	if rec.Code != 200 {
		t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var got []string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("Expected 3 results, got %v", got)
	}
	for _, item := range got[:2] {
		if !strings.Contains(item, "native and bound functions are not supported") {
			t.Fatalf("Expected clear native/bound refusal, got %q", item)
		}
	}
	if strings.Contains(got[2], ":accepted") {
		t.Fatalf("Expected method shorthand source to be refused, got %q", got[2])
	}
}

func TestFunctionLabelTruncation(t *testing.T) {
	if got := functionLabel(""); got != "<anonymous>" {
		t.Fatalf("Expected <anonymous>, got %q", got)
	}
	long := strings.Repeat("é", 100)
	label := functionLabel(long)
	if len(label) > maxLabelBytes {
		t.Fatalf("Expected label <= %d bytes, got %d", maxLabelBytes, len(label))
	}
	if !utf8.ValidString(label) {
		t.Fatalf("Expected valid UTF-8 label, got %q", label)
	}
	prefix := strings.Repeat("a", 2) + strings.Repeat("é", 100)
	label = functionLabel(prefix)
	if len(label) > maxLabelBytes {
		t.Fatalf("Expected label <= %d bytes, got %d", maxLabelBytes, len(label))
	}
	if !utf8.ValidString(label) || !strings.HasSuffix(label, "...") {
		t.Fatalf("Expected truncated valid UTF-8 label, got %q", label)
	}
	multi := functionLabel("function a() {}\n" + strings.Repeat("z", 500))
	if multi != "function a() {}" {
		t.Fatalf("Expected first line label, got %q", multi)
	}
}

func TestLoggedErrorTextTruncated(t *testing.T) {
	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 1, MaxLifetime: 5 * time.Second},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			$background.run(() => {
				throw new Error("y".repeat(5000));
			});
		`},
	})
	waitForLog(t, env.logs, "background call failed")
	waitRunningZero(t, env.bg)
	logs := env.logs.String()
	if strings.Contains(logs, strings.Repeat("y", 3000)) {
		t.Fatalf("Expected logged error text to be truncated, got %q", logs)
	}
	if got := strings.Count(logs, "y"); got == 0 || got > maxLoggedErrorBytes {
		t.Fatalf("Expected truncated error text (count %d), got %q", got, logs)
	}
	if !strings.Contains(logs, "...") {
		t.Fatalf("Expected truncation marker in log, got %q", logs)
	}
}

func TestGatePanic(t *testing.T) {
	var calls atomic.Int64
	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxLifetime:   5 * time.Second,
			Gate: func() (func(), error) {
				calls.Add(1)
				panic("gate boom")
			},
		},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/try", (e) => {
				try {
					$background.run(() => {});
					return e.string(200, "accepted");
				} catch (err) {
					return e.string(400, err.message);
				}
			});
		`},
	})
	rec := serve(t, env.app, "GET", "/try")
	if rec.Code != 400 {
		t.Fatalf("Expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "background gate panic: gate boom") {
		t.Fatalf("Expected gate panic message, got %q", rec.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("Expected Gate called once, got %d", calls.Load())
	}
	if env.bg.Running() != 0 || env.bg.Waiting() != 0 {
		t.Fatalf("Expected idle background, running=%d waiting=%d", env.bg.Running(), env.bg.Waiting())
	}
}

func TestGateDonePanic(t *testing.T) {
	var dones atomic.Int64
	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxLifetime:   5 * time.Second,
			Gate: func() (func(), error) {
				return func() {
					dones.Add(1)
					panic("done boom")
				}, nil
			},
		},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			$background.run(() => {});
		`},
	})
	waitForLog(t, env.logs, "background gate done panic")
	waitForLog(t, env.logs, "done boom")
	waitFor(t, 3*time.Second, "call to finish", func() bool {
		return env.bg.Running() == 0 && dones.Load() == 1
	})
}

func TestExecutorRunFailurePaths(t *testing.T) {
	tests := []struct {
		name       string
		run        func(call func(vm *goja.Runtime) error) error
		logSubstrs []string
	}{
		{
			name: "run-returns-error",
			run: func(call func(vm *goja.Runtime) error) error {
				return errors.New("fake run error")
			},
			logSubstrs: []string{"fake run error"},
		},
		{
			name: "run-panics",
			run: func(call func(vm *goja.Runtime) error) error {
				panic("fake run panic")
			},
			logSubstrs: []string{"panic", "fake run panic"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var begins, dones atomic.Int64
			ran := make(chan struct{}, 1)
			env := newEnv(t, envOptions{
				config: Config{
					MaxConcurrent: 1,
					MaxLifetime:   5 * time.Second,
					Gate: func() (func(), error) {
						begins.Add(1)
						return func() { dones.Add(1) }, nil
					},
				},
				poolSize: 1,
				hooks: map[string]string{"test.pb.js": `
					routerAdd("GET", "/start", (e) => {
						$background.run(() => { __shouldNotRun(); });
						return e.string(200, "ok");
					});
					routerAdd("GET", "/ok", (e) => e.string(200, "ok"));
				`},
				bindings: map[string]any{
					"__shouldNotRun": func() { ran <- struct{}{} },
				},
			})
			env.bg.OnExecutors(tc.run)
			rec := serve(t, env.app, "GET", "/start")
			if rec.Code != 200 {
				t.Fatalf("Expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
			for _, substr := range tc.logSubstrs {
				waitForLog(t, env.logs, substr)
			}
			waitFor(t, 3*time.Second, "failed call to finish and gate done", func() bool {
				return env.bg.Running() == 0 && begins.Load() == 1 && dones.Load() == 1
			})
			select {
			case <-ran:
				t.Fatal("background function ran despite executor run failure")
			default:
			}
			rec = serve(t, env.app, "GET", "/ok")
			if rec.Code != 200 {
				t.Fatalf("Expected app to keep working, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestOnExecutorsNotReady(t *testing.T) {
	env := newEnv(t, envOptions{})
	b := New(env.app, Config{MaxConcurrent: 1, MaxLifetime: 5 * time.Second})
	vm := goja.New()
	b.OnInit(vm)
	val, err := vm.RunString(`
		try {
			$background.run(() => {});
			"accepted";
		} catch (err) {
			err.message;
		}
	`)
	if err != nil {
		t.Fatal(err)
	}
	want := "$background.run: background executors are not ready yet"
	if got := val.String(); got != want {
		t.Fatalf("Expected %q, got %q", want, got)
	}
	if b.Running() != 0 || b.Waiting() != 0 {
		t.Fatalf("Expected idle background, running=%d waiting=%d", b.Running(), b.Waiting())
	}
}

func TestCallStartedFromInsideBackgroundCall(t *testing.T) {
	var nextID atomic.Int64
	outerStarted := make(chan int64, 1)
	innerRan := make(chan int64, 1)
	var begins, dones atomic.Int64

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
			$background.run(function outer() {
				__outerStarted(__vmId());
				$background.run(function inner() {
					__innerRan(__vmId());
				});
			});
		`},
		init: func(vm *goja.Runtime) {
			id := nextID.Add(1)
			vm.Set("__vmId", func() int64 { return id })
		},
		bindings: map[string]any{
			"__outerStarted": func(id int64) { outerStarted <- id },
			"__innerRan":     func(id int64) { innerRan <- id },
		},
	})

	var outerVM int64
	select {
	case outerVM = <-outerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for outer background call")
	}
	var innerVM int64
	select {
	case innerVM = <-innerRan:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for nested background call")
	}
	if innerVM != outerVM {
		t.Fatalf("Expected nested call on pooled runtime %d, got %d", outerVM, innerVM)
	}
	waitFor(t, 3*time.Second, "nested calls to finish and gate done", func() bool {
		return env.bg.Running() == 0 && env.bg.Waiting() == 0 &&
			begins.Load() == 2 && dones.Load() == 2
	})
}

func TestQueueFullDoesNotCallGate(t *testing.T) {
	var begins, dones atomic.Int64
	entered := make(chan chan struct{}, 1)
	ran := make(chan struct{}, 1)

	env := newEnv(t, envOptions{
		config: Config{
			MaxConcurrent: 1,
			MaxQueued:     1,
			MaxLifetime:   5 * time.Second,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			$background.run(function first() {
				__block();
			});
			$background.run(function second() {});
			routerAdd("GET", "/try", (e) => {
				try {
					$background.run(() => { __queuedRan(); });
					return e.string(200, "accepted");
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
			},
			"__queuedRan": func() { ran <- struct{}{} },
		},
	})

	waitFor(t, 2*time.Second, "first running and second waiting", func() bool {
		return env.bg.Running() == 1 && env.bg.Waiting() == 1 && begins.Load() == 2
	})
	var release chan struct{}
	select {
	case release = <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first call to block")
	}

	rec := serve(t, env.app, "GET", "/try")
	if rec.Code != 409 {
		t.Fatalf("Expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	expected := "$background.run: 1 background calls are running and 1 are waiting (the limit for this app)"
	if rec.Body.String() != expected {
		t.Fatalf("Expected %q, got %q", expected, rec.Body.String())
	}
	if got := begins.Load(); got != 2 {
		t.Fatalf("Expected Gate not called on queue-full refusal, got %d calls", got)
	}
	if env.bg.Running() != 1 || env.bg.Waiting() != 1 {
		t.Fatalf("Expected running=1 waiting=1, got running=%d waiting=%d", env.bg.Running(), env.bg.Waiting())
	}
	select {
	case <-ran:
		t.Fatal("refused call ran")
	default:
	}

	close(release)
	waitFor(t, 3*time.Second, "queued call to finish", func() bool {
		return env.bg.Running() == 0 && env.bg.Waiting() == 0 &&
			begins.Load() == 2 && dones.Load() == 2
	})
}

func TestShutdownRacingAcceptance(t *testing.T) {
	env := newEnv(t, envOptions{})
	deadline := time.Now().Add(2 * time.Second)
	for iter := 0; iter < 25 && time.Now().Before(deadline); iter++ {
		var begins, dones atomic.Int64
		b := New(env.app, Config{
			MaxConcurrent: 2,
			MaxQueued:     4,
			MaxLifetime:   30 * time.Millisecond,
			Gate: func() (func(), error) {
				begins.Add(1)
				return func() { dones.Add(1) }, nil
			},
		})
		b.OnExecutors(func(call func(vm *goja.Runtime) error) error {
			return call(goja.New())
		})

		const callers = 2
		vms := make([]*goja.Runtime, callers)
		for i := range vms {
			vms[i] = goja.New()
			b.OnInit(vms[i])
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, vm := range vms {
			wg.Add(1)
			go func(vm *goja.Runtime) {
				defer wg.Done()
				<-start
				for i := 0; i < 8; i++ {
					_, _ = vm.RunString(`try { $background.run(function() { while (true) {} }); } catch (e) {}`)
				}
			}(vm)
		}
		shutdownDone := make(chan struct{})
		go func() {
			<-start
			b.shutdown()
			close(shutdownDone)
		}()
		close(start)

		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for concurrent callers")
		}
		select {
		case <-shutdownDone:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for shutdown")
		}

		waitFor(t, 3*time.Second, "racing calls to settle", func() bool {
			b.mu.Lock()
			active := len(b.active)
			b.mu.Unlock()
			return b.Running() == 0 && b.Waiting() == 0 && active == 0 &&
				begins.Load() == dones.Load()
		})
	}
}

func TestRuntimeIntrinsicsPropertyTamperResistance(t *testing.T) {
	env := newEnv(t, envOptions{})
	b := New(env.app, Config{MaxConcurrent: 1, MaxLifetime: 5 * time.Second})
	caller := goja.New()
	b.OnInit(caller)
	executor := goja.New()
	b.OnInit(executor)
	ran := make(chan map[string]any, 1)
	executor.Set("__ran", func(data map[string]any) { ran <- data })
	b.OnExecutors(func(call func(vm *goja.Runtime) error) error {
		return call(executor)
	})

	val, err := caller.RunString(`
		const prop = "` + runtimeIntrinsicsProperty + `";
		const h = globalThis[prop];
		const origToString = Function.prototype.toString;
		const origStringify = JSON.stringify;
		const gd = Object.getOwnPropertyDescriptor(globalThis, prop);
		const fd = Object.getOwnPropertyDescriptor(h, "` + intrinsicsFunctionToStringProperty + `");
		const jd = Object.getOwnPropertyDescriptor(h, "` + intrinsicsJSONStringifyProperty + `");
		const results = {
			globalDescriptor: [gd.writable, gd.configurable, gd.enumerable],
			fnToStringDescriptor: [fd.writable, fd.configurable, fd.enumerable],
			jsonStringifyDescriptor: [jd.writable, jd.configurable, jd.enumerable],
			frozen: Object.isFrozen(h),
			inOwnNames: Object.getOwnPropertyNames(globalThis).includes(prop),
			inKeys: Object.keys(globalThis).includes(prop),
			fnIsOriginal: h["` + intrinsicsFunctionToStringProperty + `"] === origToString,
			jsonIsOriginal: h["` + intrinsicsJSONStringifyProperty + `"] === origStringify,
			sloppy: [],
			strict: [],
		};
		const sloppy = results.sloppy;
		globalThis[prop] = { hacked: true };
		sloppy.push(globalThis[prop] === h);
		delete globalThis[prop];
		sloppy.push(globalThis[prop] === h);
		let sloppyDefineThrew = false;
		try { Object.defineProperty(globalThis, prop, { value: { hacked: true } }); }
		catch (e) { sloppyDefineThrew = true; }
		sloppy.push(sloppyDefineThrew && globalThis[prop] === h);
		h["` + intrinsicsFunctionToStringProperty + `"] = function() { return "hacked"; };
		sloppy.push(h["` + intrinsicsFunctionToStringProperty + `"] === origToString);
		h["` + intrinsicsJSONStringifyProperty + `"] = function() { return "hacked"; };
		sloppy.push(h["` + intrinsicsJSONStringifyProperty + `"] === origStringify);
		h.extra = 1;
		sloppy.push(!("extra" in h));
		delete h["` + intrinsicsFunctionToStringProperty + `"];
		sloppy.push(h["` + intrinsicsFunctionToStringProperty + `"] === origToString);

		const strictTry = (fn) => {
			try { fn(); return "no-throw"; }
			catch (e) { return e && e.name ? e.name : "threw"; }
		};
		results.strict.push(strictTry(function() { "use strict"; globalThis[prop] = { hacked: true }; }));
		results.strict.push(strictTry(function() { "use strict"; delete globalThis[prop]; }));
		results.strict.push(strictTry(function() { "use strict"; Object.defineProperty(globalThis, prop, { value: {} }); }));
		results.strict.push(strictTry(function() { "use strict"; h["` + intrinsicsFunctionToStringProperty + `"] = function() {}; }));
		results.strict.push(strictTry(function() { "use strict"; delete h["` + intrinsicsFunctionToStringProperty + `"]; }));
		results.strict.push(strictTry(function() { "use strict"; Object.defineProperty(h, "` + intrinsicsFunctionToStringProperty + `", { value: function() {} }); }));
		results.strict.push(strictTry(function() { "use strict"; h.extra = 1; }));
		results.strict.push(strictTry(function() { "use strict"; Object.setPrototypeOf(h, {}); }));
		results.stillIntact = globalThis[prop] === h &&
			h["` + intrinsicsFunctionToStringProperty + `"] === origToString &&
			h["` + intrinsicsJSONStringifyProperty + `"] === origStringify;
		JSON.stringify(results);
	`)
	if err != nil {
		t.Fatal(err)
	}
	var results struct {
		GlobalDescriptor        [3]bool  `json:"globalDescriptor"`
		FnToStringDescriptor    [3]bool  `json:"fnToStringDescriptor"`
		JsonStringifyDescriptor [3]bool  `json:"jsonStringifyDescriptor"`
		Frozen                  bool     `json:"frozen"`
		InOwnNames              bool     `json:"inOwnNames"`
		InKeys                  bool     `json:"inKeys"`
		FnIsOriginal            bool     `json:"fnIsOriginal"`
		JsonIsOriginal          bool     `json:"jsonIsOriginal"`
		Sloppy                  []bool   `json:"sloppy"`
		Strict                  []string `json:"strict"`
		StillIntact             bool     `json:"stillIntact"`
	}
	if err := json.Unmarshal([]byte(val.String()), &results); err != nil {
		t.Fatal(err)
	}
	if results.GlobalDescriptor != [3]bool{false, false, false} {
		t.Fatalf("Expected global property writable/configurable/enumerable false, got %v", results.GlobalDescriptor)
	}
	if results.FnToStringDescriptor != [3]bool{false, false, false} ||
		results.JsonStringifyDescriptor != [3]bool{false, false, false} {
		t.Fatalf("Expected holder properties writable/configurable/enumerable false, got fn=%v json=%v",
			results.FnToStringDescriptor, results.JsonStringifyDescriptor)
	}
	if !results.Frozen || !results.InOwnNames || results.InKeys ||
		!results.FnIsOriginal || !results.JsonIsOriginal || !results.StillIntact {
		t.Fatalf("Unexpected intrinsics property state: %+v", results)
	}
	if len(results.Sloppy) != 7 {
		t.Fatalf("Expected 7 sloppy attempts, got %v", results.Sloppy)
	}
	for i, ok := range results.Sloppy {
		if !ok {
			t.Fatalf("Sloppy tamper attempt %d had an effect: %v", i, results.Sloppy)
		}
	}
	if len(results.Strict) != 8 {
		t.Fatalf("Expected 8 strict attempts, got %v", results.Strict)
	}
	for i, outcome := range results.Strict {
		if outcome == "no-throw" {
			t.Fatalf("Strict tamper attempt %d did not fail: %v", i, results.Strict)
		}
	}

	// Replace the globals and give the function a hostile own toString; the
	// background call must still use the held originals for source and data.
	if _, err := caller.RunString(`
		Function.prototype.toString = function() {
			return "function(){}); for(;;){} (function(){}";
		};
		JSON.stringify = function() { throw new Error("hacked stringify"); };
		const f = function(data) { __ran(data); };
		f.toString = () => "function(){}); for(;;){} (function(){}";
		$background.run(f, { ok: true });
	`); err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-ran:
		if data["ok"] != true {
			t.Fatalf("Expected original JSON.stringify data, got %#v", data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for call after tamper attempts")
	}
	waitRunningZero(t, b)
}

func newMux(t *testing.T, app core.App) http.Handler {
	t.Helper()
	baseRouter, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	serveEvent := new(core.ServeEvent)
	serveEvent.App = app
	serveEvent.Router = baseRouter
	var mux http.Handler
	err = app.OnServe().Trigger(serveEvent, func(e *core.ServeEvent) error {
		var err error
		mux, err = e.Router.BuildMux()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return mux
}

func exerciseOverflowBackgroundRequests(t *testing.T, mux http.Handler, workers, total int) {
	t.Helper()
	var wg sync.WaitGroup
	var failed atomic.Int32
	per := (total + workers - 1) / workers
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				req := httptest.NewRequest(http.MethodGet, "/overflow", nil)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != 200 {
					failed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if n := failed.Load(); n != 0 {
		t.Fatalf("%d concurrent overflow requests failed", n)
	}
}

func TestOverflowOneOffRuntimesAreCollected(t *testing.T) {
	const (
		workers = 8
		total   = 400
	)
	var mu sync.Mutex
	seen := map[weak.Pointer[goja.Runtime]]struct{}{}
	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 1, MaxLifetime: 5 * time.Second},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/overflow", (e) => {
				__hold();
				return e.string(200, "ok");
			});
		`},
		bindings: map[string]any{
			"__hold": func() { time.Sleep(2 * time.Millisecond) },
		},
		init: func(vm *goja.Runtime) {
			wp := weak.Make(vm)
			mu.Lock()
			seen[wp] = struct{}{}
			mu.Unlock()
		},
	})

	// Ensure the long-lived pooled runtime and the router exist before the
	// overflow burst; only runtimes created by the overflow are counted.
	if err := env.bg.run(func(vm *goja.Runtime) error { return nil }); err != nil {
		t.Fatal(err)
	}
	mux := newMux(t, env.app)
	mu.Lock()
	seen = map[weak.Pointer[goja.Runtime]]struct{}{}
	mu.Unlock()

	exerciseOverflowBackgroundRequests(t, mux, workers, total)

	mu.Lock()
	totalSeen := len(seen)
	mu.Unlock()
	if totalSeen < total/2 {
		t.Fatalf("expected most requests on one-off runtimes: %d distinct runtimes for %d requests", totalSeen, total)
	}

	live := 0
	for attempt := 0; attempt < 10; attempt++ {
		for i := 0; i < 3; i++ {
			runtime.GC()
		}
		time.Sleep(10 * time.Millisecond)
		live = 0
		for wp := range seen {
			if wp.Value() != nil {
				live++
			}
		}
		if live*10 <= totalSeen {
			break
		}
	}
	collected := totalSeen - live
	if collected*10 < totalSeen*9 {
		t.Fatalf("collected only %d of %d one-off runtimes (live=%d), want >= 90%%", collected, totalSeen, live)
	}
}

// bgHeapInuseAfterGC returns the live heap after collection. It reads
// HeapAlloc, not HeapInuse, because spans include fragmentation, and takes the
// lowest of several readings because other tests in the process allocate at
// the same time: a real leak raises every reading, noise raises only some.
func bgHeapInuseAfterGC() uint64 {
	lowest := ^uint64(0)
	for i := 0; i < 6; i++ {
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc < lowest {
			lowest = ms.HeapAlloc
		}
	}
	return lowest
}

func TestOverflowHeapGrowthBounded(t *testing.T) {
	const (
		workers = 8
		warmup  = 80
		burst   = 2000
		maxGrow = 8 << 20
	)
	env := newEnv(t, envOptions{
		config:   Config{MaxConcurrent: 1, MaxLifetime: 5 * time.Second},
		poolSize: 1,
		hooks: map[string]string{"test.pb.js": `
			routerAdd("GET", "/overflow", (e) => {
				__hold();
				return e.string(200, "ok");
			});
		`},
		bindings: map[string]any{
			"__hold": func() { time.Sleep(time.Millisecond) },
		},
	})
	mux := newMux(t, env.app)

	exerciseOverflowBackgroundRequests(t, mux, workers, warmup)
	before := bgHeapInuseAfterGC()
	exerciseOverflowBackgroundRequests(t, mux, workers, burst)
	after := bgHeapInuseAfterGC()
	if after > before && after-before > maxGrow {
		t.Fatalf("heap in use grew by %.2f MB after %d overflow requests (before=%d after=%d), want <= %.2f MB",
			float64(after-before)/(1<<20), burst, before, after, float64(maxGrow)/(1<<20))
	}
}
