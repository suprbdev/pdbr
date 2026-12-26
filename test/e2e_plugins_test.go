package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/suprbdev/pdbcore/confx"

	"github.com/suprbdev/pdbr"
	"github.com/suprbdev/pdbr/internal/config"
	"github.com/suprbdev/pdbr/internal/plugintest"
)

// pluginCache keeps the compiled test plugin between the servers of a run.
var pluginCache string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "pdbr-plugins")
	if err != nil {
		panic(err)
	}
	pluginCache = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

const pluginsSQL = `
DROP SCHEMA IF EXISTS plugins_e2e CASCADE;
CREATE SCHEMA plugins_e2e;
CREATE TABLE plugins_e2e.item (id int PRIMARY KEY, name text, secret text);
INSERT INTO plugins_e2e.item VALUES (1, 'a', 's3cret');
CREATE TABLE plugins_e2e.internal_note (id int PRIMARY KEY);
CREATE FUNCTION plugins_e2e.tenant() RETURNS text STABLE LANGUAGE sql AS $$ SELECT current_setting('app.tenant', true) $$;
`

// pluginsDB creates the schema plugins_e2e and returns a connection.
func pluginsDB(t *testing.T) *pgx.Conn {
	t.Helper()
	url := os.Getenv("PDBR_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PDBR_TEST_DATABASE_URL not set; run `make test-e2e`")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec(ctx, `DROP SCHEMA IF EXISTS plugins_e2e CASCADE`)
		_ = conn.Close(ctx)
	})
	if _, err := conn.Exec(ctx, pluginsSQL); err != nil {
		t.Fatal(err)
	}
	return conn
}

func withGuard(t *testing.T, more func(*config.Config)) func(*config.Config) {
	return func(c *config.Config) {
		c.Schema.Schemas = []string{"plugins_e2e"}
		c.Errors.Detail = "prod"
		c.Plugins.Load = []confx.PluginEntry{plugintest.Guard(t)}
		c.Plugins.CacheDir = pluginCache
		c.Plugins.Limits.CallTimeout = 5 * time.Second
		if more != nil {
			more(c)
		}
	}
}

func headersMode(c *config.Config) {
	c.Auth.Mode = "headers"
	c.Auth.Headers.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
}

func reason(t *testing.T, body []byte) string {
	t.Helper()
	var p struct{ Reason string }
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatal(err)
	}
	return p.Reason
}

func TestPluginTagsAndNames(t *testing.T) {
	pluginsDB(t)
	srv := testServer(t, withGuard(t, nil))
	res, body := get(t, srv.URL+"/api/item_v1")
	if res.StatusCode != 200 || !sameJSON(body, `[{"id":1,"name":"a"}]`) {
		t.Errorf("renamed resource without its hidden column: %d %s", res.StatusCode, body)
	}
	res, body = get(t, srv.URL+"/api/item_v1?select=secret")
	if res.StatusCode != 400 {
		t.Errorf("hidden column: %d %s", res.StatusCode, body)
	}
	res, body = get(t, srv.URL+"/api/item")
	wantProblem(t, res, body, 404, "not_found")
	if _, body = get(t, srv.URL+"/api/openapi.json"); !strings.Contains(string(body), `"/item_v1"`) || strings.Contains(string(body), "secret") {
		t.Error("the OpenAPI document does not follow the plugin")
	}
}

func TestPluginRequests(t *testing.T) {
	conn := pluginsDB(t)
	srv := testServer(t, withGuard(t, headersMode))
	tenant := map[string]string{"X-Pdbr-Claim-Tenant": "42", "X-Pdbr-Claim-Other": "hidden"}
	with := func(action string) map[string]string {
		return map[string]string{"X-Plugin": action, "X-Pdbr-Claim-Tenant": "42", "X-Pdbr-Claim-Other": "hidden"}
	}

	if res, body := do(t, http.MethodGet, srv.URL+"/api/rpc/tenant", tenant); res.StatusCode != 200 || !sameJSON(body, `"42"`) {
		t.Errorf("setting of the plugin: %d %s", res.StatusCode, body)
	}
	if res, body := do(t, http.MethodGet, srv.URL+"/api/rpc/tenant", map[string]string{"X-Pdbr-Claim-Sub": "7"}); res.StatusCode != 200 || (!sameJSON(body, `null`) && !sameJSON(body, `""`)) {
		t.Errorf("setting left over from another request: %d %s", res.StatusCode, body)
	}

	res, body := do(t, http.MethodGet, srv.URL+"/api/item_v1", with("reject"))
	if p := wantProblem(t, res, body, 403, "operation_rejected"); p.Detail != "closed for today" || reason(t, body) != "closed" {
		t.Errorf("refusal: %s", body)
	}
	res, body = do(t, http.MethodGet, srv.URL+"/api/item_v1?select=id", with("echo"))
	if p := wantProblem(t, res, body, 403, "operation_rejected"); p.Detail != "GET /item_v1 [item_v1] role= contract= claims=map[tenant:42]" {
		t.Errorf("resource as the plugin sees it: %s", p.Detail)
	}
	res, body = do(t, http.MethodGet, srv.URL+"/api/rpc/tenant", with("echo"))
	if p := wantProblem(t, res, body, 403, "operation_rejected"); p.Detail != "GET /rpc/tenant [rpc/tenant] role= contract= claims=map[tenant:42]" {
		t.Errorf("function as the plugin sees it: %s", p.Detail)
	}

	res, body = do(t, http.MethodDelete, srv.URL+"/api/item_v1/1", with("panic"))
	if p := wantProblem(t, res, body, 500, "internal"); p.Detail != "internal error" {
		t.Errorf("failure: %s", body)
	}
	var rows int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM plugins_e2e.item`).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("a request the plugin failed on ran: %d rows, %v", rows, err)
	}
	if res, body := do(t, http.MethodGet, srv.URL+"/api/item_v1", tenant); res.StatusCode != 200 {
		t.Errorf("after a failure: %d %s", res.StatusCode, body)
	}
}

func TestPluginContractsAndMetrics(t *testing.T) {
	pluginsDB(t)
	srv := testServer(t, withGuard(t, func(c *config.Config) {
		c.Contracts = []confx.Contract{{Name: "public"}, {Name: "staff"}}
		c.Metrics.Enabled = true
	}))
	for path, want := range map[string]int{
		"/api/public/item_v1": 200, "/api/staff/item_v1": 200, "/api/staff/internal_note_v1": 200, "/api/public/internal_note_v1": 404,
	} {
		if res, body := get(t, srv.URL+path); res.StatusCode != want {
			t.Errorf("%s = %d %s, want %d", path, res.StatusCode, body, want)
		}
	}
	res, body := do(t, http.MethodGet, srv.URL+"/api/staff/item_v1", map[string]string{"X-Plugin": "echo"})
	if p := wantProblem(t, res, body, 403, "operation_rejected"); !strings.Contains(p.Detail, "GET /item_v1 [item_v1]") || !strings.Contains(p.Detail, "contract=staff") {
		t.Errorf("contract as the plugin sees it: %s", p.Detail)
	}
	out := scrapeMetrics(t, srv.URL+"/metrics")
	for series, want := range map[string]float64{
		`pdbr_plugin_calls_total{hook="request",plugin="guard",result="ok"}`:       3,
		`pdbr_plugin_calls_total{hook="request",plugin="guard",result="rejected"}`: 1,
		`pdbr_plugin_calls_total{hook="names",plugin="guard",result="ok"}`:         3,
		`pdbr_plugin_call_duration_seconds_count{hook="request",plugin="guard"}`:   4,
	} {
		if got := metricValue(out, series); got != want {
			t.Errorf("%s = %v, want %v", series, got, want)
		}
	}
}

// TestPluginWatch: a rebuild uses the plugins, and one a plugin fails keeps
// the API as it was.
func TestPluginWatch(t *testing.T) {
	conn := pluginsDB(t)
	var logs syncWriter
	srv := watchServer(t, os.Getenv("PDBR_TEST_DATABASE_URL"), &logs, withGuard(t, nil))
	ctx := context.Background()
	wait := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); !done(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s never happened\n%s", what, logs.String())
			}
		}
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE plugins_e2e.later (id int PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	wait("the rebuild", func() bool { res, _ := get(t, srv.URL+"/api/later_v1"); return res.StatusCode == 200 })
	if _, err := conn.Exec(ctx, `CREATE TABLE plugins_e2e.boom (id int PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	wait("the failed rebuild", func() bool { return strings.Contains(logs.String(), "returned an empty name") })
	if res, body := get(t, srv.URL+"/api/later_v1"); res.StatusCode != 200 {
		t.Errorf("after a failed rebuild: %d %s", res.StatusCode, body)
	}
	if res, _ := get(t, srv.URL+"/api/boom"); res.StatusCode != 404 {
		t.Errorf("a table without a name of the plugin is served: %d", res.StatusCode)
	}
}

func TestPluginStopsStartup(t *testing.T) {
	conn := pluginsDB(t)
	start := func(edit func(*config.Config)) error {
		cfg := config.DefaultConfig()
		cfg.Database.URL = os.Getenv("PDBR_TEST_DATABASE_URL")
		cfg.UseConnectionIdentity()
		withGuard(t, edit)(&cfg)
		app := pdbr.New(cfg)
		defer app.Close()
		_, err := app.Handler(context.Background())
		return err
	}
	if err := start(nil); err != nil {
		t.Fatal(err)
	}
	if err := start(func(c *config.Config) { c.Plugins.Load[0].SHA256 = strings.Repeat("0", 64) }); err == nil || !strings.Contains(err.Error(), "plugin.yaml has the hash") {
		t.Errorf("wrong hash: %v", err)
	}
	if err := start(func(c *config.Config) { c.Plugins.Load[0].Allow = []string{"tags"} }); err == nil || !strings.Contains(err.Error(), "the plugin needs names") {
		t.Errorf("missing grant: %v", err)
	}
	if _, err := conn.Exec(context.Background(), `CREATE TABLE plugins_e2e.boom (id int PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if err := start(nil); err == nil || !strings.Contains(err.Error(), `plugin guard: resource_path of "boom"`) {
		t.Errorf("failed name: %v", err)
	}
	if err := start(func(c *config.Config) { c.Plugins.Disabled = []string{"guard"} }); err != nil {
		t.Errorf("disabled plugin: %v", err)
	}
}
