package e2e

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/suprbdev/pdbr/internal/config"
)

const pageCutSetup = `
DROP SCHEMA IF EXISTS e2e_pagecut CASCADE;
CREATE SCHEMA e2e_pagecut;
SET search_path TO e2e_pagecut, public;
CREATE SEQUENCE calls;
CREATE TABLE shelf (id int PRIMARY KEY);
CREATE TABLE item (id int PRIMARY KEY, shelf_id int NOT NULL REFERENCES shelf, kind int NOT NULL);
CREATE INDEX ON item (shelf_id);
CREATE INDEX ON item (kind);
CREATE TABLE note (id int PRIMARY KEY, item_id int NOT NULL REFERENCES item);
CREATE INDEX ON note (item_id);
INSERT INTO shelf SELECT generate_series(1, 5);
INSERT INTO item SELECT g, 1 + g % 5, g % 4 FROM generate_series(1, 40) g;
INSERT INTO note SELECT id, id FROM item;
CREATE FUNCTION item_ticked(i item) RETURNS int STABLE LANGUAGE plpgsql AS $$
	BEGIN PERFORM nextval('e2e_pagecut.calls'); RETURN i.id; END $$;
CREATE FUNCTION shelf_ticked(s shelf) RETURNS int STABLE LANGUAGE plpgsql AS $$
	BEGIN PERFORM nextval('e2e_pagecut.calls'); RETURN s.id; END $$;
CREATE FUNCTION note_ticked(n note) RETURNS int STABLE LANGUAGE plpgsql AS $$
	BEGIN PERFORM nextval('e2e_pagecut.calls'); RETURN n.id; END $$;
CREATE FUNCTION some_items() RETURNS SETOF item STABLE LANGUAGE sql AS 'SELECT * FROM e2e_pagecut.item';
ANALYZE shelf, item, note;
GRANT USAGE ON SCHEMA e2e_pagecut TO PUBLIC;
GRANT ALL ON ALL TABLES IN SCHEMA e2e_pagecut TO PUBLIC;
GRANT ALL ON ALL SEQUENCES IN SCHEMA e2e_pagecut TO PUBLIC;
RESET search_path;
`

// TestFieldsComputedForReturnedRowsOnly counts the calls of a computed
// column: one per row in the response, none for the row read to tell whether
// a next page exists, or for the rows offset= and distinct= skip.
func TestFieldsComputedForReturnedRowsOnly(t *testing.T) {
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
		_, _ = conn.Exec(ctx, `DROP SCHEMA IF EXISTS e2e_pagecut CASCADE`)
		_ = conn.Close(ctx)
	})
	if _, err := conn.Exec(ctx, pageCutSetup); err != nil {
		t.Fatal(err)
	}
	srv := testServer(t, func(c *config.Config) { c.Schema.Schemas = []string{"e2e_pagecut"} }).URL

	for _, tc := range []struct {
		path, want string
		calls      int64
	}{
		{"/api/item?select=ticked&limit=1", `[{"ticked":1}]`, 1},
		{"/api/item?select=ticked&limit=2&offset=5", `[{"ticked":6},{"ticked":7}]`, 2},
		{"/api/item?select=ticked&limit=5&offset=39", `[{"ticked":40}]`, 1},
		{"/api/item?select=ticked&limit=0", `[]`, 0},
		{"/api/item?select=ticked&distinct=kind&order=kind&limit=2&offset=1", `[{"ticked":1},{"ticked":2}]`, 2},
		{"/api/item?select=shelf(ticked)&limit=1", `[{"shelf":{"ticked":2}}]`, 1},
		{"/api/shelf?select=item(ticked)&limit=2&item.limit=1&item.offset=2", `[{"item":[{"ticked":15}]},{"item":[{"ticked":11}]}]`, 2},
		{"/api/shelf?select=item(note(ticked))&limit=1&item.limit=2&item.order=kind.desc", `[{"item":[{"note":[{"ticked":15}]},{"note":[{"ticked":35}]}]}]`, 2},
		{"/api/rpc/some_items?select=ticked&order=id&limit=2&offset=3", `[{"ticked":4},{"ticked":5}]`, 2},
	} {
		t.Run(tc.path, func(t *testing.T) {
			if _, err := conn.Exec(ctx, `ALTER SEQUENCE e2e_pagecut.calls RESTART`); err != nil {
				t.Fatal(err)
			}
			res, body := send(t, "GET", srv+tc.path, "", nil)
			if got := strings.Join(strings.Fields(string(body)), ""); res.StatusCode != 200 || got != tc.want {
				t.Errorf("status %d, body %s, want %s", res.StatusCode, got, tc.want)
			}
			if calls := dbInt(t, `SELECT nextval('e2e_pagecut.calls')`) - 1; calls != tc.calls {
				t.Errorf("computed column called %d times, want %d", calls, tc.calls)
			}
		})
	}
}
