package e2e

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/suprbdev/pdbr/internal/config"
)

const evalOnceSetup = `
DROP SCHEMA IF EXISTS e2e_evalonce CASCADE;
CREATE SCHEMA e2e_evalonce;
SET search_path TO e2e_evalonce, public;
CREATE SEQUENCE calls;
CREATE TYPE pair AS (a int, b int, c int);
CREATE TABLE items (id int PRIMARY KEY);
INSERT INTO items VALUES (1);
CREATE FUNCTION tick() RETURNS int STABLE LANGUAGE plpgsql AS $$
	BEGIN RETURN nextval('e2e_evalonce.calls'); END $$;
CREATE FUNCTION one_pair() RETURNS pair STABLE LANGUAGE plpgsql AS $$
	BEGIN PERFORM e2e_evalonce.tick(); RETURN ROW(1, 2, 3)::e2e_evalonce.pair; END $$;
CREATE FUNCTION items_pair(i items) RETURNS pair STABLE LANGUAGE plpgsql AS $$
	BEGIN PERFORM e2e_evalonce.tick(); RETURN ROW(1, 2, 3)::e2e_evalonce.pair; END $$;
CREATE FUNCTION items_points(i items) RETURNS geometry[] STABLE LANGUAGE plpgsql AS $$
	BEGIN PERFORM e2e_evalonce.tick(); RETURN ARRAY[ST_MakePoint(1, 2), ST_MakePoint(3, 4)]; END $$;
GRANT USAGE ON SCHEMA e2e_evalonce TO PUBLIC;
GRANT ALL ON ALL TABLES IN SCHEMA e2e_evalonce TO PUBLIC;
GRANT ALL ON ALL SEQUENCES IN SCHEMA e2e_evalonce TO PUBLIC;
RESET search_path;`

// TestFunctionValuesEvaluatedOnce: a stable function whose value is taken
// apart into several members is called once per row, not once per member.
func TestFunctionValuesEvaluatedOnce(t *testing.T) {
	dbURL := os.Getenv("PDBR_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("PDBR_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec(ctx, `DROP SCHEMA IF EXISTS e2e_evalonce CASCADE`)
		_ = conn.Close(ctx)
	})
	if _, err := conn.Exec(ctx, evalOnceSetup); err != nil {
		t.Fatal(err)
	}
	srv := testServer(t, func(c *config.Config) { c.Schema.Schemas = []string{"e2e_evalonce"} }).URL

	for _, tc := range []struct{ path, want string }{
		{"/api/rpc/one_pair", `{"a":1,"b":2,"c":3}`},
		{"/api/items?select=pair", `[{"pair":{"a":1,"b":2,"c":3}}]`},
		{"/api/items?select=points", `[{"points":[{"type":"Point","coordinates":[1,2]},{"type":"Point","coordinates":[3,4]}]}]`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			if _, err := conn.Exec(ctx, `ALTER SEQUENCE e2e_evalonce.calls RESTART`); err != nil {
				t.Fatal(err)
			}
			res, body := send(t, "GET", srv+tc.path, "", nil)
			if got := strings.Join(strings.Fields(string(body)), ""); res.StatusCode != 200 || got != tc.want {
				t.Errorf("status %d, body %s, want %s", res.StatusCode, got, tc.want)
			}
			if calls := dbInt(t, `SELECT nextval('e2e_evalonce.calls')`) - 1; calls != 1 {
				t.Errorf("function called %d times, want 1", calls)
			}
		})
	}
}
