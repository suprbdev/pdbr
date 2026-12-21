package postgis

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/suprbdev/pdbcore/introspect"
	corepostgis "github.com/suprbdev/pdbcore/postgis"
	"github.com/suprbdev/pdbcore/testutil"

	"github.com/suprbdev/pdbr/internal/api"
	"github.com/suprbdev/pdbr/internal/inflect"
	"github.com/suprbdev/pdbr/internal/parse"
	"github.com/suprbdev/pdbr/internal/plan"
	"github.com/suprbdev/pdbr/internal/plugin"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func placesTable(cat *introspect.Catalog) *introspect.Table {
	for _, t := range cat.Tables {
		if t.Name == "places" {
			return t
		}
	}
	return nil
}

func build(t *testing.T, cat *introspect.Catalog, p *Plugin) (*api.Builder, *api.Built) {
	t.Helper()
	b := api.New(cat, inflect.Default, api.Options{
		FilterIndexedOnly: true, Functions: true, BasePath: "/api", Schemas: []string{"public"},
		MaxPageSize: 100, Etags: true, Logger: quiet(),
	})
	if p != nil {
		if err := p.TransformAPI(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}
	built, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	return b, built
}

func TestPluginIdentity(t *testing.T) {
	p := New(DefaultSettings())
	if p.Name() != "postgis" || p.Priority() != 160 {
		t.Fatalf("name/priority = %s/%d", p.Name(), p.Priority())
	}
	if got := plugin.Hooks(p); !reflect.DeepEqual(got, []string{"api"}) {
		t.Fatalf("hooks = %v", got)
	}
}

func TestSettings(t *testing.T) {
	if got := New(DefaultSettings()).Settings(); got != DefaultSettings() {
		t.Fatalf("Settings() = %+v, want the defaults", got)
	}
	off := Settings{Derived: true}
	if got := New(off).Settings(); got != off {
		t.Fatalf("Settings() = %+v, want %+v", got, off)
	}
}

type spatialSurface struct{ all, filters, order, projection, aggregates bool }

func surfaceOf(s api.Surface) spatialSurface {
	return spatialSurface{s.Spatial, s.SpatialFilters, s.SpatialOrder, s.SpatialProjection, s.SpatialAggregates}
}

func TestSurfaceMatrix(t *testing.T) {
	with := func(f func(*Settings)) Settings {
		s := DefaultSettings()
		f(&s)
		return s
	}
	cases := []struct {
		settings Settings
		want     spatialSurface
	}{
		{DefaultSettings(), spatialSurface{true, true, true, true, true}},
		{with(func(s *Settings) { s.Filters = false }), spatialSurface{false, false, true, true, true}},
		{with(func(s *Settings) { s.Ordering = false }), spatialSurface{false, true, false, true, true}},
		{with(func(s *Settings) { s.Projection = false }), spatialSurface{false, true, true, false, true}},
		{with(func(s *Settings) { s.Derived = false }), spatialSurface{true, true, true, true, true}},
		{with(func(s *Settings) { s.Aggregates = false }), spatialSurface{true, true, true, true, false}},
	}
	for _, tc := range cases {
		_, built := build(t, testutil.FixtureCatalog(), New(tc.settings))
		if got := surfaceOf(built.Surface); got != tc.want {
			t.Errorf("settings %v: surface = %+v, want %+v", tc.settings, got, tc.want)
		}
	}
}

func TestPseudoColumns(t *testing.T) {
	_, built := build(t, testutil.FixtureCatalog(), New(DefaultSettings()))
	places := built.ByPath["places"]
	want := []string{
		"area", "length", "perimeter", "centroid", "envelope", "srid", "geometry_type", "is_valid",
		"x", "y", "z", "m", "num_points", "num_geometries", "start_point", "end_point",
		"point_on_surface", "wkt", "ewkt", "is_empty", "is_simple", "xmin", "ymin", "xmax", "ymax",
	}
	if got := Accessors(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Accessors = %v", got)
	}
	notOnPoint := map[string]bool{"z": true, "m": true, "start_point": true, "end_point": true}
	if n := 2*len(want) - len(notOnPoint) + 2; len(places.Pseudo) != n {
		t.Fatalf("pseudo-columns = %d, want %d: %v", len(places.Pseudo), n, places.Pseudo)
	}
	for _, col := range []string{"location", "area"} {
		for _, acc := range want {
			pc := places.Pseudo[api.PseudoKey(col, acc)]
			if col == "location" && notOnPoint[acc] {
				if pc != nil {
					t.Errorf("pseudo %s_%s registered on a 2D Point column", col, acc)
				}
				continue
			}
			if pc == nil || pc.Column.Name != col || pc.Accessor != acc || pc.Schema == nil {
				t.Errorf("pseudo %s_%s = %+v", col, acc, pc)
			}
		}
	}
	if s := places.Pseudo["~location_centroid"].Schema; s.Ref != "#/components/schemas/GeoJSON" {
		t.Errorf("centroid schema = %+v", s)
	}
	if s := places.Pseudo["~location_srid"].Schema; s.Type != "integer" {
		t.Errorf("srid schema = %+v", s)
	}
	if s := places.Pseudo["~area_is_valid"].Schema; s.Type != "boolean" {
		t.Errorf("is_valid schema = %+v", s)
	}
	if s := places.Pseudo["~location_x"].Schema; s.Type != "number" {
		t.Errorf("x schema = %+v", s)
	}
	if s := places.Pseudo["~area_start_point"].Schema; s.Ref != "#/components/schemas/GeoJSON" {
		t.Errorf("start_point schema = %+v", s)
	}
	if s := places.Pseudo["~area_ewkt"].Schema; s.Type != "string" {
		t.Errorf("ewkt schema = %+v", s)
	}
	// Non-spatial resources get none.
	if len(built.ByPath["users"].Pseudo) != 0 {
		t.Errorf("users pseudo = %v", built.ByPath["users"].Pseudo)
	}
	// derived: false registers only the distance scores, which belong to
	// ordering.
	_, off := build(t, testutil.FixtureCatalog(), New(Settings{Filters: true, Ordering: true, Projection: true, Aggregates: true}))
	if got := sortedKeys(off.ByPath["places"].Pseudo); !reflect.DeepEqual(got, []string{"~area_st_distance", "~location_st_distance"}) {
		t.Errorf("derived=false registered %v", got)
	}
}

// TestRealColumnsDoNotCollide: a real column named like a pseudo-column
// without the reserved prefix (location_srid) or like the reference
// parameter (near) changes no pseudo-column; one that starts with the
// prefix is warned about.
func TestRealColumnsDoNotCollide(t *testing.T) {
	_, base := build(t, testutil.FixtureCatalog(), New(DefaultSettings()))
	cat := testutil.FixtureCatalog()
	pt := placesTable(cat)
	pt.Columns = append(pt.Columns,
		&introspect.Column{Name: "location_srid", Position: 6, PGType: "int4", TypeSchema: "pg_catalog"},
		&introspect.Column{Name: "near", Position: 7, PGType: "text", TypeSchema: "pg_catalog"},
		&introspect.Column{Name: "~location_wkt", Position: 8, PGType: "text", TypeSchema: "pg_catalog"})
	b, built := build(t, cat, New(DefaultSettings()))
	places := built.ByPath["places"]
	if got, want := sortedKeys(places.Pseudo), sortedKeys(base.ByPath["places"].Pseudo); !reflect.DeepEqual(got, want) {
		t.Fatalf("pseudo-columns next to the real columns = %v, want %v", got, want)
	}
	if places.Field("location_srid") == nil || places.Pseudo["~location_srid"] == nil || places.Pseudo["~location_st_distance"] == nil {
		t.Fatal("real column and pseudo-column do not coexist")
	}
	found := false
	for _, w := range b.Warnings {
		if strings.Contains(w, "reserved prefix") {
			found = true
		}
	}
	if !found {
		t.Errorf("no warning for a column with the reserved prefix: %v", b.Warnings)
	}
}

func TestPseudoColumnsByTypmod(t *testing.T) {
	cases := []struct {
		spatial *introspect.SpatialType
		has     []string
		lacks   []string
	}{
		{nil, []string{"x", "z", "m", "start_point", "end_point"}, nil},
		{&introspect.SpatialType{Subtype: introspect.SpatialGeometry}, []string{"x", "z", "m", "start_point"}, nil},
		{&introspect.SpatialType{Subtype: introspect.SpatialPoint, SRID: 4326}, []string{"x", "y", "srid"}, []string{"z", "m", "start_point", "end_point"}},
		{&introspect.SpatialType{Subtype: introspect.SpatialPoint, HasZ: true}, []string{"x", "y", "z"}, []string{"m"}},
		{&introspect.SpatialType{Subtype: introspect.SpatialPoint, HasZ: true, HasM: true}, []string{"z", "m"}, nil},
		{&introspect.SpatialType{Subtype: introspect.SpatialLineString}, []string{"start_point", "end_point", "length"}, []string{"x", "y", "z", "m"}},
		{&introspect.SpatialType{Subtype: introspect.SpatialPolygon}, []string{"area", "point_on_surface", "xmin"}, []string{"x", "start_point"}},
		{&introspect.SpatialType{Subtype: "CircularString"}, []string{"start_point"}, []string{"x"}},
		{&introspect.SpatialType{Subtype: "Nonsense"}, []string{"x", "start_point"}, nil},
	}
	for _, tc := range cases {
		cat := testutil.FixtureCatalog()
		pt := placesTable(cat)
		pt.Columns[3].Spatial = tc.spatial
		_, built := build(t, cat, New(DefaultSettings()))
		places := built.ByPath["places"]
		for _, acc := range tc.has {
			if places.Pseudo["~location_"+acc] == nil {
				t.Errorf("%+v: location_%s missing", tc.spatial, acc)
			}
		}
		for _, acc := range tc.lacks {
			if places.Pseudo["~location_"+acc] != nil {
				t.Errorf("%+v: location_%s registered", tc.spatial, acc)
			}
		}
	}
}

func TestOmitTags(t *testing.T) {
	cat := testutil.FixtureCatalog()
	pt := placesTable(cat)
	pt.Columns[3].Comment = "@omit filter,order\nWhere it is."
	pt.Columns[4].Comment = "@omit filter"
	_, built := build(t, cat, New(DefaultSettings()))
	places := built.ByPath["places"]
	if places.FilterColumns["location"] || places.OrderColumns["location"] {
		t.Errorf("@omit filter,order not applied: %v %v", places.FilterColumns, places.OrderColumns)
	}
	if places.FilterColumns["area"] || !places.OrderColumns["area"] {
		t.Errorf("@omit filter on area: %v %v", places.FilterColumns, places.OrderColumns)
	}
	if !places.FilterColumns["id"] || !places.OrderColumns["owner_id"] {
		t.Errorf("scalar policy disturbed: %v %v", places.FilterColumns, places.OrderColumns)
	}
	if f, o := Omits("@behavior -filter"); !f || o {
		t.Errorf("behavior omit = %v %v", f, o)
	}
	if f, o := Omits("@omit"); !f || !o {
		t.Errorf("bare omit = %v %v", f, o)
	}
}

func TestIndexedOnlyPolicy(t *testing.T) {
	cat := testutil.FixtureCatalog()
	pt := placesTable(cat)
	var idx []*introspect.Index
	for _, ix := range pt.Indexes {
		if ix.Name != "places_location_idx" {
			idx = append(idx, ix)
		}
	}
	pt.Indexes = idx
	_, built := build(t, cat, New(DefaultSettings()))
	places := built.ByPath["places"]
	if places.FilterColumns["location"] || places.OrderColumns["location"] {
		t.Errorf("unindexed spatial column admitted: %v", places.FilterColumns)
	}
	if !places.FilterColumns["area"] || !places.OrderColumns["area"] {
		t.Errorf("GiST-indexed column dropped: %v", places.FilterColumns)
	}
}

func TestOpenAPI(t *testing.T) {
	_, built := build(t, testutil.FixtureCatalog(), New(DefaultSettings()))
	doc := built.OpenAPI
	geo := doc.Components.Schemas["GeoJSON"]
	if geo == nil || geo.Type != "object" || len(geo.Properties["type"].Enum) != 7 {
		t.Fatalf("GeoJSON schema = %+v", geo)
	}
	places := doc.Components.Schemas["places"]
	loc := places.Properties["location"]
	if len(loc.AnyOf) != 2 || loc.AnyOf[0].Ref != "#/components/schemas/GeoJSON" {
		t.Errorf("location property = %+v", loc)
	}
	srid := places.Properties["~location_srid"]
	if srid == nil || !srid.ReadOnly || !strings.Contains(srid.Description, "select=~location_srid") {
		t.Errorf("~location_srid property = %+v", srid)
	}
	cen := places.Properties["~area_centroid"]
	if cen == nil || !cen.ReadOnly || len(cen.AnyOf) != 2 || cen.AnyOf[0].Ref != "#/components/schemas/GeoJSON" {
		t.Errorf("~area_centroid property = %+v", cen)
	}
	if s := built.TypeSchema("geography", "public", ""); s.Ref != "#/components/schemas/GeoJSON" {
		t.Errorf("TypeSchema(geography) = %+v", s)
	}
	if ops := built.Extra.FilterOps["geometry"]; !reflect.DeepEqual(ops, FilterOps()) || len(ops) != len(corepostgis.Ops())-2 {
		t.Errorf("FilterOps = %v", ops)
	}
	if built.OpenAPI.Components.Schemas[api.GeoJSONFeature] == nil || built.OpenAPI.Components.Schemas[api.GeoJSONFeatureCollection] == nil {
		t.Error("Feature schemas missing")
	}
	list := doc.Paths["/places"].Get
	if mt := list.Responses["200"].Content["application/geo+json"]; mt == nil || mt.Schema.Ref != "#/components/schemas/GeoJSONFeatureCollection" {
		t.Errorf("list geo+json content = %+v", list.Responses["200"].Content)
	}
	if mt := doc.Paths["/places/{id}"].Get.Responses["200"].Content["application/geo+json"]; mt == nil || mt.Schema.Ref != "#/components/schemas/GeoJSONFeature" {
		t.Errorf("row geo+json content = %+v", mt)
	}
	if !hasParam(list.Parameters, "~geometry", "query") || !hasParam(list.Parameters, "Accept", "header") {
		t.Errorf("list parameters lack geometry/Accept")
	}
	if users := doc.Paths["/users"].Get; users.Responses["200"].Content["application/geo+json"] != nil || hasParam(users.Parameters, "~geometry", "query") {
		t.Errorf("users must not advertise geo+json")
	}
	_, off := build(t, testutil.FixtureCatalog(), New(Settings{Derived: true, Ordering: true, Projection: true, Aggregates: true}))
	if ops := off.Extra.FilterOps["geography"]; !reflect.DeepEqual(ops, []string{"is"}) {
		t.Errorf("filters=false FilterOps = %v", ops)
	}
}

func TestDisabledAndNoSpatial(t *testing.T) {
	// Plugin absent: no GeoJSON schema, no pseudo-columns, surface off.
	_, off := build(t, testutil.FixtureCatalog(), nil)
	if off.OpenAPI.Components.Schemas["GeoJSON"] != nil || len(off.ByPath["places"].Pseudo) != 0 || surfaceOf(off.Surface) != (spatialSurface{}) {
		t.Errorf("baseline has spatial surface: %+v", off.Surface)
	}
	// Plugin present but no spatial column: byte-identical OpenAPI.
	cat := testutil.FixtureCatalog()
	var tables []*introspect.Table
	for _, tb := range cat.Tables {
		if tb.Name != "places" {
			tables = append(tables, tb)
		}
	}
	cat.Tables = tables
	_, a := build(t, cat, nil)
	_, b := build(t, cat, New(DefaultSettings()))
	ja, _ := a.OpenAPI.JSON()
	jb, _ := b.OpenAPI.JSON()
	if string(ja) != string(jb) {
		t.Error("OpenAPI differs without a spatial column")
	}
	if surfaceOf(b.Surface) != (spatialSurface{}) {
		t.Errorf("surface set without spatial columns: %+v", b.Surface)
	}
}

func TestComputedSpatialColumnOnly(t *testing.T) {
	for _, pgType := range []string{"geometry", "geography"} {
		cat := testutil.FixtureCatalog()
		places := placesTable(cat)
		places.Columns = slices.DeleteFunc(places.Columns, func(c *introspect.Column) bool { return corepostgis.IsSpatial(c.PGType) })
		cat.Functions = append(cat.Functions, &introspect.Function{
			Schema: "public", Name: "places_buffered",
			Args:       []introspect.FuncArg{{Name: "p", PGType: "places", TypeSchema: "public", Mode: introspect.ArgModeIn}},
			ReturnType: pgType, ReturnTypeSchema: "public", Volatility: introspect.VolatilityStable,
		})
		_, built := build(t, cat, New(DefaultSettings()))
		if got, want := surfaceOf(built.Surface), (spatialSurface{true, true, true, true, true}); got != want {
			t.Errorf("%s: surface = %+v, want %+v", pgType, got, want)
		}
		if built.OpenAPI.Components.Schemas["GeoJSON"] == nil {
			t.Errorf("%s: no GeoJSON schema", pgType)
		}
		m, ok := built.Match("/places")
		if !ok {
			t.Fatal("no route for /places")
		}
		req := httptest.NewRequest("GET", "/api/places?buffered=st_intersects.POINT(1%202)", nil)
		if _, err := parse.Parse(built, m, req, parse.Options{ComputedFilters: true, SpatialFilters: built.Surface.SpatialFilters}); err != nil {
			t.Errorf("%s: st_intersects on the computed column: %v", pgType, err)
		}
	}
}

func TestFilterOpsMatchParser(t *testing.T) {
	ops := FilterOps()
	if len(ops) != len(plan.SpatialOps) || ops[len(ops)-1] != "is" {
		t.Fatalf("FilterOps = %v", ops)
	}
	for _, name := range ops[:len(ops)-1] {
		if _, ok := plan.SpatialOps[plan.Op(name)]; !ok {
			t.Errorf("FilterOps %q is not a parser operator", name)
		}
	}
	for op, core := range plan.SpatialOps {
		if op == plan.OpBBoxIntersectsGeom {
			continue
		}
		spec, ok := corepostgis.OpByName(core)
		if !ok || OpName(spec) != string(op) {
			t.Errorf("OpName(%s) = %q, want %q", core, OpName(spec), op)
		}
	}
}

// TestParseGates drives the parser with the Surface flags the plugin sets so
// each setting removes exactly its half of the grammar.
func TestParseGates(t *testing.T) {
	_, built := build(t, testutil.FixtureCatalog(), New(DefaultSettings()))
	requests := map[string]string{
		"filters":    "/places?location=st_intersects.SRID%3D4326%3BPOINT(1%202)",
		"ordering":   "/places?order=location.st_distance.asc&~near=POINT(1%202)",
		"projection": "/places?select=location(transform=3857)",
		"derived":    "/places?select=~location_srid",
	}
	parseWith := func(t *testing.T, opts parse.Options, target string) error {
		t.Helper()
		m, ok := built.Match(target[:strings.IndexAny(target+"?", "?")])
		if !ok {
			t.Fatalf("no route for %s", target)
		}
		_, err := parse.Parse(built, m, httptest.NewRequest("GET", "/api"+target, nil), opts)
		return err
	}
	for name, target := range requests {
		all := parse.Options{Spatial: true}
		if err := parseWith(t, all, target); err != nil {
			t.Errorf("%s with Spatial: %v", name, err)
		}
		none := parse.Options{}
		err := parseWith(t, none, target)
		if name == "derived" {
			if err != nil {
				t.Errorf("pseudo-columns must not depend on a gate: %v", err)
			}
		} else if err == nil {
			t.Errorf("%s parsed with every gate off", name)
		}
	}
	for name, opts := range map[string]parse.Options{
		"filters":    {SpatialFilters: true},
		"ordering":   {SpatialOrder: true},
		"projection": {SpatialProjection: true},
	} {
		for other, target := range requests {
			err := parseWith(t, opts, target)
			switch {
			case other == name || other == "derived":
				if err != nil {
					t.Errorf("gate %s: %s failed: %v", name, other, err)
				}
			case err == nil:
				t.Errorf("gate %s let %s through", name, other)
			}
		}
	}
}

func hasParam(ps []*api.Parameter, name, in string) bool {
	for _, p := range ps {
		if p.Name == name && p.In == in {
			return true
		}
	}
	return false
}
