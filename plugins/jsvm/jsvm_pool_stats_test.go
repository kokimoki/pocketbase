package jsvm

import (
	"testing"

	"github.com/pocketbase/pocketbase/tests"
)

func TestOnPoolStatsConfig(t *testing.T) {
	t.Parallel()

	testApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	defer testApp.Cleanup()

	config := Config{
		HooksDir:         t.TempDir(),
		MigrationsDir:    t.TempDir(),
		TypesDir:         t.TempDir(),
		HooksPoolSize:    1,
		HooksPoolMaxSize: 2,
	}

	var calls int
	var get func() (size, busy int)
	config.OnPoolStats = func(g func() (size, busy int)) {
		calls++
		get = g
	}

	if err := Register(testApp, config); err != nil {
		t.Fatal(err)
	}

	if calls != 1 {
		t.Fatalf("Expected OnPoolStats to be called once, got %d", calls)
	}
	if get == nil {
		t.Fatal("Expected stat getter to be non-nil")
	}
	if size, busy := get(); size != 1 || busy != 0 {
		t.Fatalf("Expected initial pool stats (1, 0), got (%d, %d)", size, busy)
	}
}
