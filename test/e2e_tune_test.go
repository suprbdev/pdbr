package e2e

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/suprbdev/pdbcore/tune"

	"github.com/suprbdev/pdbr"
	"github.com/suprbdev/pdbr/internal/config"
)

// TestTune: App.Tune reads the database's limits and settings, sizes the pool
// from the given CPUs and stays within max_connections.
func TestTune(t *testing.T) {
	url := os.Getenv("PDBR_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PDBR_TEST_DATABASE_URL not set; run `make test-e2e`")
	}
	cfg := config.DefaultConfig()
	cfg.Database.URL = url
	cfg.UseConnectionIdentity()
	app := pdbr.New(cfg)
	defer app.Close()
	ctx := context.Background()
	if err := app.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	var maxConns int
	if err := app.Pool().QueryRow(ctx, "SELECT current_setting('max_connections')::int").Scan(&maxConns); err != nil {
		t.Fatal(err)
	}
	r := app.Tune(ctx, pdbr.TuneOptions{Goal: tune.Throughput, DBCPUs: 4, Replicas: 1})
	if r.Server == nil || r.Server.Limits.MaxConnections != maxConns || len(r.Warnings) > 0 {
		t.Fatalf("server = %+v, warnings %q", r.Server, r.Warnings)
	}
	got := map[string]string{}
	for _, s := range r.Suggestions {
		got[s.Name] = s.Suggested
	}
	if got["database.max_conns"] != "8" || got["jit"] != "off" {
		t.Errorf("suggestions = %v", got)
	}
	r = app.Tune(ctx, pdbr.TuneOptions{DBCPUs: 10000, Replicas: 1})
	if n := r.Pool; n >= maxConns || n < 2 {
		t.Errorf("pool for 10000 CPUs = %d, want it within max_connections %d", n, maxConns)
	}
	var b bytes.Buffer
	if err := r.WriteText(&b, ""); err != nil || !strings.Contains(b.String(), "Lowered to fit max_connections") ||
		!strings.Contains(b.String(), "pdbr_db_pool_empty_acquire_wait_seconds_total") {
		t.Errorf("text (%v):\n%s", err, b.String())
	}
}
