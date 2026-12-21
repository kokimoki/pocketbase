package jsvm

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/require"
)

type poolFakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *poolFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *poolFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func poolItemsLen(p *vmsPool) int {
	p.mux.RLock()
	defer p.mux.RUnlock()
	return len(p.items)
}

func poolItemVM(p *vmsPool, i int) *goja.Runtime {
	p.mux.RLock()
	defer p.mux.RUnlock()
	return p.items[i].vm
}

func poolTimerArmed(p *vmsPool) bool {
	p.mux.RLock()
	defer p.mux.RUnlock()
	return p.timer != nil
}

func waitForPoolCondition(t testing.TB, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("Timed out waiting for %s", desc)
		}
		time.Sleep(time.Millisecond)
	}
}

// runPoolBurstWithDeadline starts n concurrent pool.run callbacks that block
// until all entered, runs during while they are held and fails on timeout.
func runPoolBurstWithDeadline(
	t testing.TB,
	pool *vmsPool,
	n int,
	timeout time.Duration,
	during func(),
) []*goja.Runtime {
	t.Helper()

	entered := make(chan *goja.Runtime, n)
	release := make(chan struct{})
	errs := make(chan error, n)

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := pool.run(func(vm *goja.Runtime) error {
				entered <- vm
				<-release
				return nil
			})
			if err != nil {
				errs <- err
			}
		}()
	}

	deadline := time.Now().Add(timeout)
	waitDeadline := func(desc string, fn func()) {
		done := make(chan struct{})
		go func() {
			fn()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Until(deadline)):
			close(release)
			t.Fatalf("Timed out waiting for %s", desc)
		}
	}

	vms := make([]*goja.Runtime, 0, n)
	waitDeadline("pool callbacks to enter", func() {
		for i := 0; i < n; i++ {
			vms = append(vms, <-entered)
		}
	})
	if during != nil {
		during()
	}
	close(release)
	waitDeadline("pool callbacks to return", wg.Wait)

	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	return vms
}

func uniqueVMs(vms []*goja.Runtime) map[*goja.Runtime]struct{} {
	out := make(map[*goja.Runtime]struct{}, len(vms))
	for _, vm := range vms {
		out[vm] = struct{}{}
	}
	return out
}

// burstPoolRun starts n concurrent pool.run calls, waits until all of them are
// inside their callbacks and then releases them together.
func burstPoolRun(t testing.TB, pool *vmsPool, n int, call func(vm *goja.Runtime) error) []*goja.Runtime {
	t.Helper()

	entered := make(chan *goja.Runtime, n)
	release := make(chan struct{})
	errs := make(chan error, n)

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			err := pool.run(func(vm *goja.Runtime) error {
				entered <- vm
				if call != nil {
					if err := call(vm); err != nil {
						<-release
						return err
					}
				}
				<-release
				return nil
			})
			if err != nil {
				errs <- err
			}
		}()
	}

	vms := make([]*goja.Runtime, 0, n)
	for i := 0; i < n; i++ {
		vms = append(vms, <-entered)
	}

	close(release)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}

	return vms
}

func writeRequireTestModule(t testing.TB) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "pool_test_module.js")
	content := `__countModuleLoad(); module.exports = { answer: 42 };`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPoolFixedSizeDefaultBehavior(t *testing.T) {
	for _, tc := range []struct {
		name    string
		maxSize int
	}{
		{"default", 0},
		{"max-equal-size", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var factoryCalls atomic.Int64
			pool := newPoolConfig(1, tc.maxSize, 0, func() *goja.Runtime {
				factoryCalls.Add(1)
				return goja.New()
			})

			if got := factoryCalls.Load(); got != 1 {
				t.Fatalf("Expected 1 prewarmed runtime, got %d factory calls", got)
			}

			const total = 6
			vms := burstPoolRun(t, pool, total, nil)

			if got := len(uniqueVMs(vms)); got != total {
				t.Fatalf("Expected %d distinct runtimes, got %d", total, got)
			}
			if got := factoryCalls.Load(); got != total {
				t.Fatalf("Expected %d factory calls (1 prewarmed + %d one-offs), got %d", total, total-1, got)
			}
			if got := poolItemsLen(pool); got != 1 {
				t.Fatalf("Expected the pool to stay at size 1, got %d", got)
			}

			if err := pool.run(func(vm *goja.Runtime) error { return nil }); err != nil {
				t.Fatal(err)
			}
			if got := factoryCalls.Load(); got != total {
				t.Fatalf("Expected the pooled runtime to be reused, got %d factory calls", got)
			}
		})
	}
}

func TestPoolElasticGrowthReuseAndRequireCache(t *testing.T) {
	modulePath := writeRequireTestModule(t)

	registry := new(require.Registry)
	var factoryCalls, moduleLoads atomic.Int64
	factory := func() *goja.Runtime {
		factoryCalls.Add(1)
		vm := goja.New()
		registry.Enable(vm)
		vm.Set("__countModuleLoad", func() {
			moduleLoads.Add(1)
		})
		return vm
	}

	pool := newPoolConfig(1, 4, time.Minute, factory)
	if got := factoryCalls.Load(); got != 1 {
		t.Fatalf("Expected 1 prewarmed runtime, got %d", got)
	}

	script := fmt.Sprintf(`
		if (require(%q).answer !== 42) {
			throw new Error("unexpected module export");
		}
	`, modulePath)
	runRequire := func(vm *goja.Runtime) error {
		_, err := vm.RunString(script)
		return err
	}

	first := burstPoolRun(t, pool, 4, runRequire)
	if got := len(uniqueVMs(first)); got != 4 {
		t.Fatalf("Expected 4 distinct runtimes, got %d", got)
	}
	if got := factoryCalls.Load(); got != 4 {
		t.Fatalf("Expected the pool to grow to 4 with 4 factory calls, got %d", got)
	}
	if got := poolItemsLen(pool); got != 4 {
		t.Fatalf("Expected pool size 4, got %d", got)
	}
	if got := moduleLoads.Load(); got != 4 {
		t.Fatalf("Expected the module to load once per pooled runtime (4), got %d", got)
	}

	second := burstPoolRun(t, pool, 4, runRequire)
	if got := len(uniqueVMs(second)); got != 4 {
		t.Fatalf("Expected 4 distinct runtimes in the second burst, got %d", got)
	}
	if got := factoryCalls.Load(); got != 4 {
		t.Fatalf("Expected the later burst to reuse the pool (4 factory calls), got %d", got)
	}
	if got := moduleLoads.Load(); got != 4 {
		t.Fatalf("Expected the module to stay cached per pooled runtime (4 loads), got %d", got)
	}

	for i := 0; i < 10; i++ {
		if err := pool.run(runRequire); err != nil {
			t.Fatal(err)
		}
	}
	if got := factoryCalls.Load(); got != 4 {
		t.Fatalf("Expected sequential calls to reuse pooled runtimes, got %d factory calls", got)
	}
	if got := moduleLoads.Load(); got != 4 {
		t.Fatalf("Expected no extra module loads on sequential calls, got %d", got)
	}
}

func TestPoolIdlePruningDropsOnlyIdleExtras(t *testing.T) {
	clock := &poolFakeClock{t: time.Unix(1000, 0)}

	var factoryCalls atomic.Int64
	pool := newPoolConfig(1, 4, time.Minute, func() *goja.Runtime {
		factoryCalls.Add(1)
		return goja.New()
	})
	pool.now = clock.Now

	baseVM := poolItemVM(pool, 0)

	// Grow to max 4.
	burstPoolRun(t, pool, 4, nil)
	if got := poolItemsLen(pool); got != 4 {
		t.Fatalf("Expected pool size 4, got %d", got)
	}

	// Use all 4 runtimes so the extras' idle timer is refreshed.
	clock.Advance(30 * time.Second)
	burstPoolRun(t, pool, 4, nil)
	if got := factoryCalls.Load(); got != 4 {
		t.Fatalf("Expected no growth on the second burst, got %d factory calls", got)
	}

	// 50s since last use: below the 60s timeout, nothing is dropped.
	clock.Advance(50 * time.Second)
	if err := pool.run(func(vm *goja.Runtime) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := poolItemsLen(pool); got != 4 {
		t.Fatalf("Expected extras to survive before the idle timeout, got pool size %d", got)
	}

	// 61s since last use: the three extras are dropped, the base is kept.
	clock.Advance(11 * time.Second)
	if err := pool.run(func(vm *goja.Runtime) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := poolItemsLen(pool); got != 1 {
		t.Fatalf("Expected expired extras to be pruned to size 1, got %d", got)
	}
	if got := poolItemVM(pool, 0); got != baseVM {
		t.Fatal("Expected the first prewarmed runtime to never be pruned")
	}
	if got := factoryCalls.Load(); got != 4 {
		t.Fatalf("Expected pruning not to call the factory, got %d factory calls", got)
	}

	// Even after a very long idle period the base runtime stays.
	clock.Advance(24 * time.Hour)
	if err := pool.run(func(vm *goja.Runtime) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := poolItemsLen(pool); got != 1 {
		t.Fatalf("Expected the base runtime to stay after a long idle period, got %d", got)
	}
	if got := poolItemVM(pool, 0); got != baseVM {
		t.Fatal("Expected the base runtime to be the same runtime")
	}
}

func TestPoolIdleTimerDropsExtrasWithoutAcquire(t *testing.T) {
	var factoryCalls atomic.Int64
	pool := newPoolConfig(1, 4, 100*time.Millisecond, func() *goja.Runtime {
		factoryCalls.Add(1)
		return goja.New()
	})

	baseVM := poolItemVM(pool, 0)
	if poolTimerArmed(pool) {
		t.Fatal("Expected no timer while the pool is at base size")
	}

	burstPoolRun(t, pool, 4, nil)
	if got := poolItemsLen(pool); got != 4 {
		t.Fatalf("Expected pool size 4 after burst, got %d", got)
	}
	if !poolTimerArmed(pool) {
		t.Fatal("Expected the idle timer to be armed after growing above base size")
	}

	// No further acquire happens here: the timer alone must drop the extras.
	waitForPoolCondition(t, 3*time.Second, "idle timer to drop extras", func() bool {
		return poolItemsLen(pool) == 1
	})

	if got := factoryCalls.Load(); got != 4 {
		t.Fatalf("Expected pruning not to call the factory, got %d factory calls", got)
	}
	if got := poolItemVM(pool, 0); got != baseVM {
		t.Fatal("Expected the first prewarmed runtime to never be pruned")
	}
	size, busy := pool.stats()
	if size != 1 || busy != 0 {
		t.Fatalf("Expected stats (1, 0) after pruning, got (%d, %d)", size, busy)
	}
	if poolTimerArmed(pool) {
		t.Fatal("Expected no timer after pruning back to base size")
	}

	// Dropped slots must be cleared for GC.
	pool.mux.RLock()
	sizeNow := len(pool.items)
	backing := append([]*poolItem(nil), pool.items[:cap(pool.items)]...)
	pool.mux.RUnlock()
	for i := sizeNow; i < len(backing); i++ {
		if backing[i] != nil {
			t.Fatalf("Expected dropped pool slot %d to be nil", i)
		}
	}
}

func TestPoolTimerNotArmedAtBaseOrDefault(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    int
		maxSize int
		timeout time.Duration
	}{
		{"default", 1, 0, 0},
		{"max-equal-size", 1, 1, 0},
		{"elastic-at-base", 1, 4, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newPoolConfig(tc.size, tc.maxSize, tc.timeout, func() *goja.Runtime {
				return goja.New()
			})
			if poolTimerArmed(pool) {
				t.Fatal("Expected no timer right after construction")
			}

			if tc.name == "elastic-at-base" {
				if err := pool.run(func(vm *goja.Runtime) error { return nil }); err != nil {
					t.Fatal(err)
				}
				if poolTimerArmed(pool) {
					t.Fatal("Expected no timer while an elastic pool stays at base size")
				}
				return
			}

			// Fixed-size pools never arm a timer, not even after one-off overflow.
			burstPoolRun(t, pool, 3, nil)
			if poolTimerArmed(pool) {
				t.Fatal("Expected no timer in the fixed/default pool configuration")
			}
			if got := poolItemsLen(pool); got != tc.size {
				t.Fatalf("Expected pool size %d, got %d", tc.size, got)
			}
		})
	}
}

func TestPoolExpiredExtraReusedBeforeRebuild(t *testing.T) {
	clock := &poolFakeClock{t: time.Unix(1000, 0)}

	var factoryCalls atomic.Int64
	pool := newPoolConfig(1, 2, time.Minute, func() *goja.Runtime {
		factoryCalls.Add(1)
		return goja.New()
	})
	pool.now = clock.Now

	baseVM := poolItemVM(pool, 0)
	burstPoolRun(t, pool, 2, nil)
	if got := factoryCalls.Load(); got != 2 {
		t.Fatalf("Expected 2 factory calls after growing, got %d", got)
	}
	extraVM := poolItemVM(pool, 1)

	// Keep the base runtime busy so the next acquire must consider the extra.
	entered := make(chan *goja.Runtime, 1)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- pool.run(func(vm *goja.Runtime) error {
			entered <- vm
			<-release
			return nil
		})
	}()
	if held := <-entered; held != baseVM {
		t.Fatalf("Expected the base runtime to be acquired, got %p (base %p)", held, baseVM)
	}

	// The extra is now past its idle timeout but still free.
	clock.Advance(2 * time.Minute)

	var used *goja.Runtime
	if err := pool.run(func(vm *goja.Runtime) error {
		used = vm
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if used != extraVM {
		t.Fatalf("Expected the expired free extra to be reused, got %p (extra %p)", used, extraVM)
	}
	if got := factoryCalls.Load(); got != 2 {
		t.Fatalf("Expected no rebuild when reusing an expired extra, got %d factory calls", got)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestPoolFactoryPanicReleasesGrowthReservation(t *testing.T) {
	var factoryCalls atomic.Int64
	pool := newPoolConfig(1, 2, time.Minute, func() *goja.Runtime {
		if factoryCalls.Add(1) == 2 {
			panic("factory boom")
		}
		return goja.New()
	})

	// Keep the base runtime busy so the next call tries to grow.
	entered := make(chan *goja.Runtime, 1)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- pool.run(func(vm *goja.Runtime) error {
			entered <- vm
			<-release
			return nil
		})
	}()
	<-entered

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("Expected the panicking factory to panic")
			}
		}()
		_ = pool.run(func(vm *goja.Runtime) error { return nil })
	}()

	pool.mux.RLock()
	growing := pool.growing
	pool.mux.RUnlock()
	if growing != 0 {
		t.Fatalf("Expected the failed factory to release its reservation, growing=%d", growing)
	}
	size, busy := pool.stats()
	if size != 1 || busy != 1 {
		t.Fatalf("Expected stats (1, 1) after failed growth, got (%d, %d)", size, busy)
	}

	// The released reservation allows a later growth attempt.
	if err := pool.run(func(vm *goja.Runtime) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if size, _ := pool.stats(); size != 2 {
		t.Fatalf("Expected later growth to succeed to size 2, got %d", size)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestPoolConcurrentGrowthNeverExceedsMax(t *testing.T) {
	const (
		baseSize = 1
		maxSize  = 8
		workers  = 64
	)
	var factoryCalls atomic.Int64
	pool := newPoolConfig(baseSize, maxSize, time.Minute, func() *goja.Runtime {
		factoryCalls.Add(1)
		// Widen the window where concurrent growth reservations overlap.
		time.Sleep(200 * time.Microsecond)
		return goja.New()
	})

	var checked bool
	vms := runPoolBurstWithDeadline(t, pool, workers, 10*time.Second, func() {
		checked = true
		size, busy := pool.stats()
		if size > maxSize {
			t.Fatalf("Expected at most %d pooled runtimes, got %d", maxSize, size)
		}
		if size != maxSize {
			t.Fatalf("Expected the pool to grow to %d under %d callers, got %d", maxSize, workers, size)
		}
		if busy != size {
			t.Fatalf("Expected all %d pooled runtimes to be busy, got %d", size, busy)
		}
	})
	if !checked {
		t.Fatal("Expected concurrent growth verification to run")
	}

	size, busy := pool.stats()
	if size != maxSize || busy != 0 {
		t.Fatalf("Expected stats (%d, 0) after the burst, got (%d, %d)", maxSize, size, busy)
	}
	if got := len(uniqueVMs(vms)); got != workers {
		t.Fatalf("Expected %d distinct runtimes, got %d", workers, got)
	}
	if got := factoryCalls.Load(); got < workers {
		t.Fatalf("Expected at least %d factory calls, got %d", workers, got)
	}
}

func TestPoolStats(t *testing.T) {
	pool := newPoolConfig(1, 3, time.Minute, func() *goja.Runtime {
		return goja.New()
	})

	size, busy := pool.stats()
	if size != 1 || busy != 0 {
		t.Fatalf("Expected initial stats (1, 0), got (%d, %d)", size, busy)
	}

	runPoolBurstWithDeadline(t, pool, 3, 5*time.Second, func() {
		size, busy := pool.stats()
		if size != 3 || busy != 3 {
			t.Fatalf("Expected stats (3, 3) during burst, got (%d, %d)", size, busy)
		}
	})

	size, busy = pool.stats()
	if size != 3 || busy != 0 {
		t.Fatalf("Expected stats (3, 0) after burst, got (%d, %d)", size, busy)
	}

	// One-off overflow runtimes are not counted as pooled.
	runPoolBurstWithDeadline(t, pool, 5, 5*time.Second, func() {
		size, busy := pool.stats()
		if size != 3 || busy != 3 {
			t.Fatalf("Expected stats stay (3, 3) with overflow callers, got (%d, %d)", size, busy)
		}
	})
}

func TestPoolMaxOverflowCreatesOneOff(t *testing.T) {
	var factoryCalls atomic.Int64
	pool := newPoolConfig(1, 2, time.Minute, func() *goja.Runtime {
		factoryCalls.Add(1)
		return goja.New()
	})

	// Three concurrent callers with max 2: 1 prewarmed + 1 grown + 1 one-off.
	vms := burstPoolRun(t, pool, 3, nil)
	if got := len(uniqueVMs(vms)); got != 3 {
		t.Fatalf("Expected 3 distinct runtimes (including the one-off), got %d", got)
	}
	if got := factoryCalls.Load(); got != 3 {
		t.Fatalf("Expected 3 factory calls (2 pooled + 1 one-off), got %d", got)
	}
	if got := poolItemsLen(pool); got != 2 {
		t.Fatalf("Expected the one-off runtime not to be added to the pool, got pool size %d", got)
	}

	// A later burst of 2 must reuse the pooled runtimes without factory calls.
	vms = burstPoolRun(t, pool, 2, nil)
	if got := len(uniqueVMs(vms)); got != 2 {
		t.Fatalf("Expected 2 distinct pooled runtimes, got %d", got)
	}
	if got := factoryCalls.Load(); got != 3 {
		t.Fatalf("Expected the later burst to reuse the pooled runtimes, got %d factory calls", got)
	}
	if got := poolItemsLen(pool); got != 2 {
		t.Fatalf("Expected pool size to remain 2, got %d", got)
	}
}

func TestPoolElasticHammer(t *testing.T) {
	modulePath := writeRequireTestModule(t)

	registry := new(require.Registry)
	var factoryCalls atomic.Int64
	factory := func() *goja.Runtime {
		factoryCalls.Add(1)
		vm := goja.New()
		registry.Enable(vm)
		vm.Set("__countModuleLoad", func() {})
		return vm
	}

	const (
		maxSize    = 6
		workers    = 32
		iterations = 150
	)
	pool := newPoolConfig(1, maxSize, 200*time.Microsecond, factory)
	program := goja.MustCompile("hammer.js", fmt.Sprintf(`require(%q); 1 + 1;`, modulePath), false)

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				err := pool.run(func(vm *goja.Runtime) error {
					_, err := vm.RunProgram(program)
					return err
				})
				if err != nil {
					errs <- err
					return
				}
				if (w+i)%17 == 0 {
					time.Sleep(300 * time.Microsecond)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}

	if got := poolItemsLen(pool); got > maxSize {
		t.Fatalf("Expected pool size <= %d, got %d", maxSize, got)
	}
	if got := factoryCalls.Load(); got < 1 {
		t.Fatalf("Expected the factory to be called at least once, got %d", got)
	}

	time.Sleep(time.Millisecond)
	if err := pool.run(func(vm *goja.Runtime) error {
		_, err := vm.RunProgram(program)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := poolItemsLen(pool); got != 1 {
		t.Fatalf("Expected all expired extras to be pruned, got pool size %d", got)
	}
}

func BenchmarkPoolConcurrentRequire(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("module.exports = {\n")
	for i := 0; sb.Len() < 20*1024; i++ {
		fmt.Fprintf(&sb, "  key%05d: \"value-%05d-xxxxxxxxxxxxxxxx\",\n", i, i)
	}
	sb.WriteString("};\n")

	modulePath := filepath.Join(b.TempDir(), "bench_module.js")
	if err := os.WriteFile(modulePath, []byte(sb.String()), 0644); err != nil {
		b.Fatal(err)
	}
	program := goja.MustCompile(modulePath, fmt.Sprintf(`require(%q);`, modulePath), false)

	for _, maxSize := range []int{0, 8} {
		b.Run(fmt.Sprintf("max=%d", maxSize), func(b *testing.B) {
			registry := new(require.Registry)
			var factoryCalls atomic.Int64
			factory := func() *goja.Runtime {
				factoryCalls.Add(1)
				vm := goja.New()
				registry.Enable(vm)
				return vm
			}
			pool := newPoolConfig(1, maxSize, 0, factory)

			b.ReportAllocs()
			b.ResetTimer()

			var next atomic.Int64
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for next.Add(1) <= int64(b.N) {
						err := pool.run(func(vm *goja.Runtime) error {
							_, err := vm.RunProgram(program)
							return err
						})
						if err != nil {
							b.Error(err)
							return
						}
					}
				}()
			}
			close(start)
			wg.Wait()

			b.StopTimer()
			b.ReportMetric(float64(factoryCalls.Load()), "factory-calls")
		})
	}
}
