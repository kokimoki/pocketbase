package pages

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/dop251/goja"
)

func exerciseOverflowRequests(t *testing.T, mux http.Handler, workers, total int) {
	t.Helper()
	var wg sync.WaitGroup
	var failed atomic.Int32
	per := (total + workers - 1) / workers
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				req := httptest.NewRequest(http.MethodGet, "/", nil)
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
		t.Fatalf("%d concurrent requests failed", n)
	}
}

func TestOverflowOneOffRuntimesAreCollected(t *testing.T) {
	const (
		workers = 8
		total   = 400
	)
	var mu sync.Mutex
	seen := map[weak.Pointer[goja.Runtime]]struct{}{}
	te := newTestEnv(t, map[string]string{
		"+layout.ejs": `<html><%- slot() %></html>`,
		"index.ejs":   `<%= 1 + 1 %>`,
	}, envOptions{
		pool: 1,
		configure: func(c *Config) {
			c.AroundRun = func(vm *goja.Runtime, run func() error) error {
				wp := weak.Make(vm)
				mu.Lock()
				seen[wp] = struct{}{}
				mu.Unlock()
				// Keep each runtime busy long enough that the 8 concurrent
				// requests overflow the single pooled runtime.
				time.Sleep(2 * time.Millisecond)
				return run()
			}
		},
	})

	exerciseOverflowRequests(t, te.mux, workers, total)

	mu.Lock()
	totalSeen := len(seen)
	mu.Unlock()
	if totalSeen < 2 {
		t.Fatalf("expected overflow runtimes, found %d distinct runtimes", totalSeen)
	}
	oneOff := totalSeen - 1 // one long-lived pooled runtime (pool size 1)
	if oneOff < total/2 {
		t.Fatalf("expected most requests on one-off runtimes: %d distinct for %d requests", totalSeen, total)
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
		if live <= 1 {
			break
		}
	}
	if live > 1 {
		collected := oneOff - (live - 1)
		t.Fatalf("live runtimes=%d, want at most pool size 1 (%d of %d one-off runtimes collected)", live, collected, oneOff)
	}
}

// heapInuseAfterGC returns the live heap after collection. It reads HeapAlloc,
// not HeapInuse, because spans include fragmentation, and takes the lowest of
// several readings because other tests in the process allocate at the same
// time: a real leak raises every reading, noise raises only some.
func heapInuseAfterGC() uint64 {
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
	te := newTestEnv(t, map[string]string{
		"+layout.ejs":     `<html><%- slot() %></html>`,
		"index.ejs":       `<%= data.v %>`,
		"index.ts":        `const lib = require('lib'); module.exports = { load(ctx) { return { v: lib.v } } }`,
		"_private/lib.ts": `module.exports = { v: 'ok' }`,
	}, envOptions{
		pool: 1,
		configure: func(c *Config) {
			c.AroundRun = func(vm *goja.Runtime, run func() error) error {
				time.Sleep(time.Millisecond)
				return run()
			}
		},
	})

	exerciseOverflowRequests(t, te.mux, workers, warmup)
	before := heapInuseAfterGC()
	exerciseOverflowRequests(t, te.mux, workers, burst)
	after := heapInuseAfterGC()
	if after > before && after-before > maxGrow {
		t.Fatalf("heap in use grew by %.2f MB after %d overflow requests (before=%d after=%d), want <= %.2f MB",
			float64(after-before)/(1<<20), burst, before, after, float64(maxGrow)/(1<<20))
	}
}

func runtimeCacheKeysOnPool(t *testing.T, te *testEnv) map[string]bool {
	t.Helper()
	run := te.pages.getRun()
	if run == nil {
		t.Fatal("no run")
	}
	var keys map[string]bool
	err := run(func(vm *goja.Runtime) error {
		c := lookupRuntimeCache(vm)
		if c == nil {
			return nil
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		keys = make(map[string]bool, len(c.entries))
		for k := range c.entries {
			keys[k] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if keys == nil {
		t.Fatal("pooled runtime has no runtime cache")
	}
	return keys
}

func TestReloadPrunesRuntimeCacheEntries(t *testing.T) {
	t.Parallel()
	fsys := mapFS(map[string]string{
		"keep-page.ejs": `keep`,
		"gone-page.ejs": `gone`,
		"keep-api.ts":   `module.exports = { get(ctx) { return ctx.res.text('keep') } }`,
		"gone-api.ts":   `module.exports = { get(ctx) { return ctx.res.text('gone') } }`,
	})
	te := newTestEnvFS(t, fsys, envOptions{pool: 1})
	for _, p := range []string{"/keep-page", "/gone-page", "/keep-api", "/gone-api"} {
		res := te.req(t, http.MethodGet, p, nil, nil)
		bodyString(t, res)
		if res.StatusCode != 200 {
			t.Fatalf("%s status=%d", p, res.StatusCode)
		}
	}

	old := te.pages.table.Load()
	gonePageKey := "tpl:" + old.templates["gone-page.ejs"].file + "|" + old.templates["gone-page.ejs"].hash
	goneAPIKey := "mod:" + old.code["gone-api.ts"].file + "|" + old.code["gone-api.ts"].hash
	keepPageKey := "tpl:" + old.templates["keep-page.ejs"].file + "|" + old.templates["keep-page.ejs"].hash
	keepAPIKey := "mod:" + old.code["keep-api.ts"].file + "|" + old.code["keep-api.ts"].hash

	keys := runtimeCacheKeysOnPool(t, te)
	for _, k := range []string{gonePageKey, goneAPIKey, keepPageKey, keepAPIKey} {
		if !keys[k] {
			t.Fatalf("expected cache entry %q before reload; have %v", k, keys)
		}
	}

	delete(fsys, "gone-page.ejs")
	delete(fsys, "gone-api.ts")
	if err := te.pages.Reload(); err != nil {
		t.Fatal(err)
	}
	// Next use of the pooled runtime must drop entries whose hashes are no
	// longer in the route table.
	for _, p := range []string{"/keep-page", "/keep-api"} {
		res := te.req(t, http.MethodGet, p, nil, nil)
		bodyString(t, res)
		if res.StatusCode != 200 {
			t.Fatalf("%s after reload status=%d", p, res.StatusCode)
		}
	}

	keys = runtimeCacheKeysOnPool(t, te)
	for _, k := range []string{gonePageKey, goneAPIKey} {
		if keys[k] {
			t.Fatalf("stale per-runtime cache entry %q survived reload; have %v", k, keys)
		}
	}
	for _, k := range []string{keepPageKey, keepAPIKey} {
		if !keys[k] {
			t.Fatalf("current per-runtime cache entry %q was dropped; have %v", k, keys)
		}
	}
}
