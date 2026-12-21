package jsvm

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"github.com/dop251/goja"
)

func newTestJSVMConfig(t *testing.T, hooksFiles map[string]string) Config {
	t.Helper()

	hooksDir := t.TempDir()
	for name, content := range hooksFiles {
		if err := os.WriteFile(filepath.Join(hooksDir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	return Config{
		HooksDir:      hooksDir,
		MigrationsDir: t.TempDir(),
		TypesDir:      t.TempDir(),
	}
}

func TestOnExecutors(t *testing.T) {
	t.Parallel()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer testApp.Cleanup()

	config := newTestJSVMConfig(t, map[string]string{
		"test.pb.js": `// test`,
	})
	config.HooksPoolSize = 1
	config.OnInit = func(vm *goja.Runtime) {
		vm.Set("__onInitMarker", "ok")
	}

	var calls int
	var run func(call func(vm *goja.Runtime) error) error
	config.OnExecutors = func(r func(call func(vm *goja.Runtime) error) error) {
		calls++
		run = r
	}

	if err := Register(testApp, config); err != nil {
		t.Fatal(err)
	}

	if calls != 1 {
		t.Fatalf("Expected OnExecutors to be called once, got %d", calls)
	}

	if run == nil {
		t.Fatal("Expected run func to be non-nil")
	}

	err = run(func(vm *goja.Runtime) error {
		_, err := vm.RunString(`
			if (typeof $app === "undefined") {
				throw new Error("Expected $app to be defined");
			}

			if (typeof __onInitMarker === "undefined" || __onInitMarker !== "ok") {
				throw new Error("Expected OnInit to be applied");
			}
		`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOnExecutorsConcurrency(t *testing.T) {
	t.Parallel()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer testApp.Cleanup()

	config := newTestJSVMConfig(t, map[string]string{
		"test.pb.js": `// test`,
	})
	config.HooksPoolSize = 2
	config.OnInit = func(vm *goja.Runtime) {
		vm.Set("__onInitMarker", "ok")
	}

	var run func(call func(vm *goja.Runtime) error) error
	config.OnExecutors = func(r func(call func(vm *goja.Runtime) error) error) {
		run = r
	}

	if err := Register(testApp, config); err != nil {
		t.Fatal(err)
	}

	const total = 8

	entered := make(chan *goja.Runtime, total)
	release := make(chan struct{})
	errs := make(chan error, total)

	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			err := run(func(vm *goja.Runtime) error {
				entered <- vm

				_, err := vm.RunString(`
					if (typeof $app === "undefined") {
						throw new Error("Expected $app to be defined");
					}

					if (typeof __onInitMarker === "undefined" || __onInitMarker !== "ok") {
						throw new Error("Expected OnInit to be applied");
					}
				`)
				if err != nil {
					return err
				}

				<-release

				return nil
			})
			if err != nil {
				errs <- err
			}
		}()
	}

	unique := map[*goja.Runtime]struct{}{}
	for i := 0; i < total; i++ {
		unique[<-entered] = struct{}{}
	}

	close(release)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}

	if len(unique) != total {
		t.Fatalf("Expected %d distinct runtimes, got %d", total, len(unique))
	}
}

func TestOnExecutorsElasticPool(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		hooks map[string]string
	}{
		{"with hook file", map[string]string{"test.pb.js": `// test`}},
		{"without hook files", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			testApp, err := tests.NewTestApp()
			if err != nil {
				t.Fatal(err)
			}
			defer testApp.Cleanup()

			config := newTestJSVMConfig(t, tc.hooks)
			config.HooksPoolSize = 1
			config.HooksPoolMaxSize = 4

			var mu sync.Mutex
			created := 0
			config.OnInit = func(vm *goja.Runtime) {
				mu.Lock()
				created++
				mu.Unlock()
			}

			var run func(call func(vm *goja.Runtime) error) error
			config.OnExecutors = func(r func(call func(vm *goja.Runtime) error) error) {
				run = r
			}

			if err := Register(testApp, config); err != nil {
				t.Fatal(err)
			}

			createdCount := func() int {
				mu.Lock()
				defer mu.Unlock()
				return created
			}

			// OnInit also runs for the loader runtime.
			if got := createdCount(); got != 2 {
				t.Fatalf("Expected 1 prewarmed executor runtime + loader, got %d", got)
			}

			runBurst := func(n int) {
				entered := make(chan *goja.Runtime, n)
				release := make(chan struct{})
				errs := make(chan error, n)

				var wg sync.WaitGroup
				for i := 0; i < n; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()

						err := run(func(vm *goja.Runtime) error {
							entered <- vm
							<-release
							return nil
						})
						if err != nil {
							errs <- err
						}
					}()
				}

				for i := 0; i < n; i++ {
					<-entered
				}

				close(release)
				wg.Wait()
				close(errs)

				for err := range errs {
					t.Fatal(err)
				}
			}

			runBurst(4)
			if got := createdCount(); got != 5 {
				t.Fatalf("Expected the pool to grow to 4 executor runtimes + loader, got %d", got)
			}

			runBurst(4)
			if got := createdCount(); got != 5 {
				t.Fatalf("Expected the grown runtimes to be reused (4 executors + loader), got %d", got)
			}
		})
	}
}

func TestOnPoolStats(t *testing.T) {
	t.Parallel()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer testApp.Cleanup()

	config := newTestJSVMConfig(t, nil)
	config.HooksPoolSize = 1
	config.HooksPoolMaxSize = 3

	var calls int
	var get func() (size, busy int)
	config.OnPoolStats = func(g func() (size, busy int)) {
		calls++
		get = g
	}

	var run func(call func(vm *goja.Runtime) error) error
	config.OnExecutors = func(r func(call func(vm *goja.Runtime) error) error) {
		run = r
	}

	if err := Register(testApp, config); err != nil {
		t.Fatal(err)
	}

	if calls != 1 {
		t.Fatalf("Expected OnPoolStats to be called once, got %d", calls)
	}
	if get == nil || run == nil {
		t.Fatal("Expected both stat getter and executor run func to be non-nil")
	}

	if size, busy := get(); size != 1 || busy != 0 {
		t.Fatalf("Expected initial pool stats (1, 0), got (%d, %d)", size, busy)
	}

	entered := make(chan struct{}, 3)
	release := make(chan struct{})
	errs := make(chan error, 3)

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := run(func(vm *goja.Runtime) error {
				entered <- struct{}{}
				<-release
				return nil
			})
			if err != nil {
				errs <- err
			}
		}()
	}

	for i := 0; i < 3; i++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("Timed out waiting for executor callbacks")
		}
	}
	if size, busy := get(); size != 3 || busy != 3 {
		close(release)
		t.Fatalf("Expected pool stats (3, 3) during burst, got (%d, %d)", size, busy)
	}

	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if size, busy := get(); size != 3 || busy != 0 {
		t.Fatalf("Expected pool stats (3, 0) after burst, got (%d, %d)", size, busy)
	}
}

func TestOnExecutorsRuntimeReuse(t *testing.T) {
	t.Parallel()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer testApp.Cleanup()

	config := newTestJSVMConfig(t, map[string]string{
		"test.pb.js": `// test`,
	})
	config.HooksPoolSize = 1

	var run func(call func(vm *goja.Runtime) error) error
	config.OnExecutors = func(r func(call func(vm *goja.Runtime) error) error) {
		run = r
	}

	if err := Register(testApp, config); err != nil {
		t.Fatal(err)
	}

	err = run(func(vm *goja.Runtime) error {
		_, err := vm.RunString(`globalThis.__leftover = "abc"`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	// pooled runtimes are reused, so globals from one call remain visible to the next
	err = run(func(vm *goja.Runtime) error {
		_, err := vm.RunString(`
			if (globalThis.__leftover !== "abc") {
				throw new Error("Expected global to persist between pooled runs");
			}
		`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOnExecutorsCallError(t *testing.T) {
	t.Parallel()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer testApp.Cleanup()

	config := newTestJSVMConfig(t, map[string]string{
		"test.pb.js": `// test`,
	})

	var run func(call func(vm *goja.Runtime) error) error
	config.OnExecutors = func(r func(call func(vm *goja.Runtime) error) error) {
		run = r
	}

	if err := Register(testApp, config); err != nil {
		t.Fatal(err)
	}

	expectedErr := errors.New("test error")

	err = run(func(vm *goja.Runtime) error {
		return expectedErr
	})
	if !errors.Is(err, expectedErr) {
		t.Fatalf("Expected error %v, got %v", expectedErr, err)
	}
}

func TestOnExecutorsCallPanic(t *testing.T) {
	t.Parallel()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer testApp.Cleanup()

	config := newTestJSVMConfig(t, map[string]string{
		"test.pb.js": `// test`,
	})
	config.HooksPoolSize = 1

	var run func(call func(vm *goja.Runtime) error) error
	config.OnExecutors = func(r func(call func(vm *goja.Runtime) error) error) {
		run = r
	}

	if err := Register(testApp, config); err != nil {
		t.Fatal(err)
	}

	var panicked any
	var firstVM *goja.Runtime
	func() {
		defer func() {
			panicked = recover()
		}()

		_ = run(func(vm *goja.Runtime) error {
			firstVM = vm
			panic("test_panic")
		})
	}()

	if panicked != "test_panic" {
		t.Fatalf("Expected panic to propagate, got %v", panicked)
	}

	// the pool does not recover from panics and the busy vm is not returned to the pool
	var nextVM *goja.Runtime
	err = run(func(vm *goja.Runtime) error {
		nextVM = vm
		_, err := vm.RunString(`1 + 1`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	if nextVM == firstVM {
		t.Fatal("Expected the panicked vm to remain busy and not be reused")
	}
}

func TestOnExecutorsNoHooks(t *testing.T) {
	t.Parallel()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer testApp.Cleanup()

	config := newTestJSVMConfig(t, nil)
	config.HooksDir = filepath.Join(t.TempDir(), "pb_hooks") // missing hooks dir
	config.OnInit = func(vm *goja.Runtime) {
		vm.Set("__onInitMarker", "ok")
	}

	var calls int
	var run func(call func(vm *goja.Runtime) error) error
	config.OnExecutors = func(r func(call func(vm *goja.Runtime) error) error) {
		calls++
		run = r
	}

	if err := Register(testApp, config); err != nil {
		t.Fatal(err)
	}

	if calls != 1 {
		t.Fatalf("Expected OnExecutors to be called once, got %d", calls)
	}

	err = run(func(vm *goja.Runtime) error {
		_, err := vm.RunString(`
			if (typeof $app === "undefined") {
				throw new Error("Expected $app to be defined");
			}

			if (typeof __onInitMarker === "undefined" || __onInitMarker !== "ok") {
				throw new Error("Expected OnInit to be applied");
			}

			if (typeof cronAdd !== "function" || typeof cronRemove !== "function") {
				throw new Error("Expected cronAdd and cronRemove to be defined");
			}
		`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestOnExecutorsNil(t *testing.T) {
	t.Parallel()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer testApp.Cleanup()

	config := newTestJSVMConfig(t, map[string]string{
		"test.pb.js": `
			onTerminate((e) => {
				if (typeof $app === "undefined") {
					throw new Error("Expected $app to be defined");
				}

				e.next();
			})
		`,
	})

	if err := Register(testApp, config); err != nil {
		t.Fatal(err)
	}

	event := new(core.TerminateEvent)
	event.App = testApp
	if err := testApp.OnTerminate().Trigger(event, func(e *core.TerminateEvent) error {
		return e.Next()
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOnExecutorsInterrupt(t *testing.T) {
	t.Parallel()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer testApp.Cleanup()

	config := newTestJSVMConfig(t, map[string]string{
		"test.pb.js": `// test`,
	})
	config.HooksPoolSize = 1

	var run func(call func(vm *goja.Runtime) error) error
	config.OnExecutors = func(r func(call func(vm *goja.Runtime) error) error) {
		run = r
	}

	if err := Register(testApp, config); err != nil {
		t.Fatal(err)
	}

	var firstVM *goja.Runtime
	interrupted := make(chan struct{})
	err = run(func(vm *goja.Runtime) error {
		firstVM = vm

		go func() {
			defer close(interrupted)

			time.Sleep(50 * time.Millisecond)
			vm.Interrupt("deadline")
		}()

		_, err := vm.RunString(`while (true) {}`)
		return err
	})
	<-interrupted

	var interruptedErr *goja.InterruptedError
	if !errors.As(err, &interruptedErr) {
		t.Fatalf("Expected *goja.InterruptedError, got %T (%v)", err, err)
	}

	if interruptedErr.Value() != "deadline" {
		t.Fatalf("Expected interrupt value %q, got %v", "deadline", interruptedErr.Value())
	}

	// the pool does not call ClearInterrupt, but goja resets it when the interrupted
	// top-level program unwinds, so the reused pooled runtime is usable again
	var secondVM *goja.Runtime
	err = run(func(vm *goja.Runtime) error {
		secondVM = vm
		_, err := vm.RunString(`1 + 1`)
		return err
	})
	if secondVM != firstVM {
		t.Fatal("Expected the pooled runtime to be reused")
	}
	if err != nil {
		t.Fatal(err)
	}

	// an interrupt raised while the runtime is not running stays pending because
	// the pool does not call ClearInterrupt, so the next run fails until it is cleared
	err = run(func(vm *goja.Runtime) error {
		vm.Interrupt("idle_deadline")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	err = run(func(vm *goja.Runtime) error {
		_, err := vm.RunString(`1 + 1`)
		return err
	})
	var idleInterruptedErr *goja.InterruptedError
	if !errors.As(err, &idleInterruptedErr) {
		t.Fatalf("Expected *goja.InterruptedError on the reused runtime, got %T (%v)", err, err)
	}
	if idleInterruptedErr.Value() != "idle_deadline" {
		t.Fatalf("Expected interrupt value %q, got %v", "idle_deadline", idleInterruptedErr.Value())
	}

	// a host can clear a pending interrupt before using the runtime
	err = run(func(vm *goja.Runtime) error {
		vm.Interrupt("idle_deadline")
		vm.ClearInterrupt()

		_, err := vm.RunString(`1 + 1`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
