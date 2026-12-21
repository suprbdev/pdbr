package compile

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/suprbdev/pdbcore/introspect"
	"github.com/suprbdev/pdbcore/postgis"

	"github.com/suprbdev/pdbr/internal/api"
	"github.com/suprbdev/pdbr/internal/plan"
)

// jsonBuildObjectChunk keeps each json_build_object call under PostgreSQL's
// 100-argument limit; wider selections splice the chunks' text together.
const jsonBuildObjectChunk = 40 // pairs (80 args)

// evalOnce ends a subquery that names an expression for several references.
// PostgreSQL otherwise pulls the subquery up and copies the expression to
// each of them; it never pulls up a subquery with an OFFSET, and drops the
// zero one from the plan.
const evalOnce = " OFFSET 0"

// pairList collects the members of a response object in order. Two
// members answering under the same key are a user error unless they are
// the same expression (a column selected twice, or named again after *):
// replacing one would silently drop its value, and with it any bind
// parameter its SQL holds. Spread members join their parent's list under
// the same rule.
type pairList struct {
	keys   []string // response keys
	keySQL []string // rendered keys: literals, or bind parameters for request-supplied keys
	vals   []string
	pos    map[string]int
}

func newPairList() *pairList { return &pairList{pos: map[string]int{}} }

// add appends a member under key, rendered as keySQL.
func (l *pairList) add(key, keySQL, val string) error {
	if i, ok := l.pos[key]; ok {
		if l.vals[i] == val {
			return nil
		}
		return errUser(CodeInvalidSelect, "two select items answer under %q; alias one of them", key)
	}
	l.pos[key] = len(l.vals)
	l.keys = append(l.keys, key)
	l.keySQL = append(l.keySQL, keySQL)
	l.vals = append(l.vals, val)
	return nil
}

// object renders the members as one json object.
func (l *pairList) object() string { return l.objectExcept(-1) }

// objectExcept renders every member but the one at index skip.
func (l *pairList) objectExcept(skip int) string {
	pairs := make([]string, 0, 2*len(l.vals))
	for i := range l.vals {
		if i != skip {
			pairs = append(pairs, l.keySQL[i], l.vals[i])
		}
	}
	return buildJSONObject(pairs)
}

func plainSpatial(c *introspect.Column) bool {
	return c != nil && postgis.IsSpatial(c.PGType) && !c.IsArray
}

// rowJSON compiles a projection node over its resource into a json
// expression plus the LEFT JOIN LATERAL clauses it needs against alias.
func (s *stmt) rowJSON(node *plan.Node, alias string, depth int) (string, []string, error) {
	pl, laterals, err := s.rowPairs(node, alias, depth)
	if err != nil {
		return "", nil, err
	}
	return pl.object(), laterals, nil
}

// rootJSON renders the root row of a read: the plain row object, or under
// Accept: application/geo+json a GeoJSON Feature whose geometry is the
// chosen spatial select item and whose properties are the remaining items,
// embeds included.
func (s *stmt) rootJSON(node *plan.Node, alias string) (string, []string, error) {
	if s.plan.Accept != plan.AcceptGeoJSON {
		return s.rowJSON(node, alias, 0)
	}
	cands := geoCandidates(node)
	key := s.plan.Geometry
	switch {
	case key == "" && len(cands) > 0:
		key = cands[0]
	case key == "":
		return "", nil, errNotAcceptable("application/geo+json needs a geometry or geography column in select=")
	case !slices.Contains(cands, key):
		return "", nil, errUser(CodeInvalidSelect, "geometry=%s is not a spatial column in select=", key)
	}
	s.geoKey = &key
	pl, laterals, err := s.rowPairs(node, alias, 0)
	s.geoKey = nil
	if err != nil {
		return "", nil, err
	}
	i := pl.pos[key]
	feature := buildJSONObject([]string{
		"'type'", "'Feature'",
		"'geometry'", pl.vals[i],
		"'properties'", pl.objectExcept(i),
	})
	return feature, laterals, nil
}

// geoCandidates lists, in selection order, the response keys of the plain
// spatial columns a Feature geometry can come from: arrays, JSON paths,
// casts, computed columns and derived accessors never qualify.
func geoCandidates(node *plan.Node) []string {
	var keys []string
	add := func(k string) {
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	if node.Star {
		for _, f := range node.Resource.Columns {
			if plainSpatial(f.Column) {
				add(f.Key)
			}
		}
	}
	for i := range node.Fields {
		f := &node.Fields[i]
		if !plainSpatial(f.Column) || len(f.Path) > 0 || f.Cast != nil {
			continue
		}
		add(f.Key(node.Resource))
	}
	return keys
}

// featureCollection wraps the aggregated page rows of a GeoJSON response.
func (s *stmt) featureCollection(features string) string {
	if s.plan.Accept != plan.AcceptGeoJSON {
		return features
	}
	return buildJSONObject([]string{"'type'", "'FeatureCollection'", "'features'", features})
}

// rowPairs is rowJSON before the object is built: the members of a
// projection node, spread embeds hoisted (pairList states the duplicate-key
// rule).
func (s *stmt) rowPairs(node *plan.Node, alias string, depth int) (*pairList, []string, error) {
	if depth > s.maxDepth {
		return nil, nil, errUser(CodeDepthExceeded, "embed depth exceeds limit (%d)", s.maxDepth)
	}
	r := node.Resource
	if r == nil {
		return nil, nil, fmt.Errorf("compile: projection node without resource")
	}
	pl := newPairList()
	var laterals []string
	if node.Star {
		for _, f := range r.Columns {
			expr, err := s.columnJSON(alias, f.Column, nil, depth)
			if err != nil {
				return nil, nil, err
			}
			if err := pl.add(f.Key, quoteLiteral(f.Key), expr); err != nil {
				return nil, nil, err
			}
		}
	}
	for i := range node.Fields {
		f := &node.Fields[i]
		if f.Agg != nil {
			return nil, nil, errUser(CodeInvalidSelect, "aggregate functions are only valid on list reads, in to-many embeds and in to-one spreads")
		}
		key, expr, err := s.fieldJSON(r, f, alias, depth)
		if err != nil {
			return nil, nil, err
		}
		keySQL := ""
		if depth != 0 || s.geoKey == nil || key != *s.geoKey {
			keySQL = s.pairKey(f, key)
		}
		if err := pl.add(key, keySQL, expr); err != nil {
			return nil, nil, err
		}
	}
	for i := range node.Embeds {
		e := &node.Embeds[i]
		if e.Relation == nil {
			return nil, nil, fmt.Errorf("compile: embed %q is not resolved", e.Key)
		}
		if e.Spread {
			child, lat, err := s.spreadEmbed(e, alias, depth+1)
			if err != nil {
				return nil, nil, err
			}
			for j := range child.vals {
				if err := pl.add(child.keys[j], child.keySQL[j], child.vals[j]); err != nil {
					return nil, nil, err
				}
			}
			laterals = append(laterals, lat)
			continue
		}
		key := e.Alias
		if key == "" {
			key = e.Key
		}
		var expr, lat string
		var err error
		if e.Relation.ToMany() {
			expr, lat, err = s.manyEmbed(e, alias, depth+1)
		} else {
			expr, lat, err = s.oneEmbed(e, alias, depth+1)
		}
		if err != nil {
			return nil, nil, err
		}
		keySQL := quoteLiteral(key)
		if e.Alias != "" {
			keySQL = s.keyParam(key)
		}
		if err := pl.add(key, keySQL, expr); err != nil {
			return nil, nil, err
		}
		laterals = append(laterals, lat)
	}
	return pl, laterals, nil
}

// fieldJSON renders one selected field: its response key and value expression.
func (s *stmt) fieldJSON(r *api.Resource, f *plan.FieldSel, alias string, depth int) (string, string, error) {
	switch {
	case f.Column != nil && (len(f.Path) > 0 || f.Cast != nil):
		return f.Key(r), s.fieldValueJSON(alias, f), nil
	case f.Column != nil:
		key := f.Alias
		if key == "" {
			key = f.Column.Name
			if fld := r.FieldByColumn(f.Column.Name); fld != nil {
				key = fld.Key
			}
		}
		expr, err := s.columnJSON(alias, f.Column, f.Args, depth)
		return key, expr, err
	case f.Computed != nil:
		key := f.Alias
		if key == "" {
			key = f.Computed.Key
		}
		expr, err := s.computedJSON(f.Computed, f.Node, f.CallArgs, alias, depth+1)
		return key, expr, err
	case f.Pseudo != nil:
		key := f.Alias
		if key == "" {
			key = f.Pseudo.Key
		}
		expr, err := s.pseudoJSON(f, alias)
		return key, expr, err
	}
	return "", "", fmt.Errorf("compile: empty field selection")
}

// buildJSONObject renders pairs (key literal, value expression, …) as a
// json object in pair order. json has no || operator, so an object wider
// than one json_build_object call is spliced from its chunks' text: every
// chunk but the first loses its opening brace, every chunk but the last its
// closing one.
func buildJSONObject(pairs []string) string {
	if len(pairs) == 0 {
		return "'{}'::json"
	}
	var chunks []string
	for i := 0; i < len(pairs); i += jsonBuildObjectChunk * 2 {
		end := min(i+jsonBuildObjectChunk*2, len(pairs))
		chunks = append(chunks, "json_build_object("+strings.Join(pairs[i:end], ", ")+")")
	}
	if len(chunks) == 1 {
		return chunks[0]
	}
	for i, c := range chunks {
		switch i {
		case 0:
			chunks[i] = "left(" + c + "::text, -1)"
		case len(chunks) - 1:
			chunks[i] = "substr(" + c + "::text, 2)"
		default:
			chunks[i] = "substr(left(" + c + "::text, -1), 2)"
		}
	}
	return "(" + strings.Join(chunks, " || ', ' || ") + ")::json"
}

// columnJSON renders a column value for inclusion in the JSON response.
func (s *stmt) columnJSON(alias string, c *introspect.Column, args map[string]any, depth int) (string, error) {
	ref := colRef(alias, c.Name)
	if postgis.IsSpatial(c.PGType) && !c.IsArray {
		return s.spatialFieldSQL(ref, c, args)
	}
	return s.typedJSON(ref, c, depth)
}

// typedJSON renders the value at ref, of c's type, for the JSON response:
// composites attribute by attribute (compositeJSON), rows of a table
// through its resource's readable columns (rowValueJSON), arrays element
// by element where the element needs it, raster values as null (their
// bytes are never returned) and scalars through exprJSON.
func (s *stmt) typedJSON(ref string, c *introspect.Column, depth int) (string, error) {
	if comp := s.compositeFor(c); comp != nil {
		return s.compositeJSON(ref, comp, c.IsArray, depth+1)
	}
	if t := api.RowTable(s.catalog(), c); t != nil {
		return s.rowValueJSON(ref, t, c.IsArray, depth+1)
	}
	if postgis.IsRaster(strings.TrimPrefix(c.PGType, "_")) {
		return "NULL::json", nil
	}
	if c.IsArray {
		if postgis.IsSpatial(c.PGType) {
			// to_json on a geometry[] would emit WKB hex strings; map each
			// element through ST_AsGeoJSON instead.
			return s.spatialArrayJSON(ref), nil
		}
		return "to_json(" + ref + ")", nil
	}
	return s.exprJSON(ref, c), nil
}

// renderedRef returns the SQL value JSON paths, casts and aggregate inputs
// read for a column: the column itself, or, for a type api.NestsRows
// reports, its rendered form as jsonb so that no hidden column or raster
// byte of a nested row is reachable.
func (s *stmt) renderedRef(alias string, c *introspect.Column) string {
	ref := colRef(alias, c.Name)
	if !api.NestsRows(s.catalog(), c) {
		return ref
	}
	expr, err := s.typedJSON(ref, c, 0)
	if err != nil {
		s.fail(err)
		return "NULL::jsonb"
	}
	return "(" + expr + ")::jsonb"
}

// exprJSON renders a scalar value expression for the JSON response: 64-bit
// and arbitrary-precision numbers as strings (no precision loss), bytea as
// base64, spatial values as GeoJSON, pgvector vector and halfvec values as
// arrays of numbers, cubes as lists of coordinates and earth locations as
// {lat, lon} objects (their contrib codecs); enum labels pass through
// verbatim.
func (s *stmt) exprJSON(ref string, c *introspect.Column) string {
	if postgis.IsSpatial(c.PGType) {
		return postgis.OutputSQL(ref, postgis.Output{JSON: true})
	}
	if v, ok := api.DistanceOnly(s.catalog(), c); ok && v.Codec != nil {
		return v.Codec.OutputJSONSQL(ref)
	}
	switch strings.TrimPrefix(c.PGType, "_") {
	case "int8", "numeric", "money":
		return "(" + ref + ")::text"
	case "bytea":
		return "encode(" + ref + ", 'base64')"
	}
	return ref
}

// spatialArrayJSON renders a geometry/geography array as a JSON array of
// GeoJSON objects, preserving element order and NULL-ness of the array itself.
func (s *stmt) spatialArrayJSON(ref string) string {
	elem := s.alias("g")
	return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE (SELECT coalesce(json_agg(%s ORDER BY %s.o), '[]'::json) FROM (SELECT generate_subscripts(%s, 1) AS o) %s) END",
		ref, postgis.OutputSQL("("+ref+")["+elem+".o]", postgis.Output{JSON: true}), elem, ref, elem)
}

// spatialFieldSQL renders a selected spatial column, applying the optional
// buffer, simplify and transform arguments before the value is encoded as
// GeoJSON, with precision decimal digits when given.
func (s *stmt) spatialFieldSQL(ref string, c *introspect.Column, args map[string]any) (string, error) {
	expr, _, err := s.spatialArgs(ref, postgis.FlavourOf(c.PGType), args)
	if err != nil {
		return "", err
	}
	digits, ok, err := s.precisionArg(args)
	if err != nil || !ok {
		return postgis.OutputSQL(expr, postgis.Output{JSON: true}), err
	}
	return postgis.OutputSQL(expr, postgis.Output{JSON: true, Precision: digits}), nil
}

// spatialArgs applies buffer=, then simplify=, then transform= to a spatial
// expression, returning it with the flavour it now has: ST_Buffer keeps a
// geography a geography, simplify and transform produce geometry.
func (s *stmt) spatialArgs(ref string, flavour postgis.Flavour, args map[string]any) (string, postgis.Flavour, error) {
	expr := ref
	if v, ok := args["buffer"]; ok && v != nil {
		d, err := toFloat(v)
		if err == nil {
			err = postgis.CheckBuffer(d)
		}
		if err != nil {
			return "", flavour, errUser(CodeInvalidSelect, "buffer must be a finite number")
		}
		expr = postgis.BufferSQL(expr, s.param(d))
	}
	if v, ok := args["simplify"]; ok && v != nil {
		tol, err := toFloat(v)
		if err != nil || tol < 0 {
			return "", flavour, errUser(CodeInvalidSelect, "simplify must be a number >= 0")
		}
		expr = postgis.SimplifySQL(expr, s.param(tol), flavour)
		flavour = postgis.Geometry
	}
	if v, ok := args["transform"]; ok && v != nil {
		srid, err := toFloat(v)
		if err != nil || srid <= 0 || srid != float64(int(srid)) {
			return "", flavour, errUser(CodeInvalidSelect, "transform must be a positive integer SRID")
		}
		expr = postgis.TransformSQL(expr, int(srid), flavour)
		flavour = postgis.Geometry
	}
	return expr, flavour, nil
}

// precisionArg binds the precision= argument (GeoJSON decimal digits),
// reporting whether it was given.
func (s *stmt) precisionArg(args map[string]any) (string, bool, error) {
	v, ok := args["precision"]
	if !ok || v == nil {
		return "", false, nil
	}
	f, err := toFloat(v)
	if err != nil || f != math.Trunc(f) || f < 0 || f > postgis.MaxPrecision {
		return "", false, errUser(CodeInvalidSelect, "precision must be an integer between 0 and %d", postgis.MaxPrecision)
	}
	return s.param(int64(f)), true, nil
}

// pseudoJSON renders a pseudo-column: a raster accessor, pixel value or
// summary statistics, a score, a contrib accessor or derived value, a
// full-text headline, or a derived spatial accessor (~<col>_area, …), whose
// projection arguments apply to the owning column before the accessor
// runs.
func (s *stmt) pseudoJSON(f *plan.FieldSel, alias string) (string, error) {
	p, args := f.Pseudo, f.Args
	if p.Raster != nil {
		return s.rasterPseudoSQL(p, args, alias)
	}
	if p.Score != nil {
		return s.scoreSQL(p, args, alias)
	}
	if p.Contrib != nil {
		return s.contribPseudoSQL(p, args, alias)
	}
	if p.Headline != nil {
		return s.headlineSQL(p, f.Headline, alias)
	}
	d, ok := derivedFor(p.Accessor)
	if !ok {
		return "", fmt.Errorf("compile: unknown spatial accessor %q", p.Accessor)
	}
	expr, flavour, err := s.spatialArgs(colRef(alias, p.Column.Name), postgis.FlavourOf(p.Column.PGType), args)
	if err != nil {
		return "", err
	}
	if _, ok := args["precision"]; ok && !d.GeoJSON {
		return "", errUser(CodeInvalidSelect, "precision applies to GeoJSON values; %s is not one", p.Key)
	}
	digits, ok, err := s.precisionArg(args)
	if err != nil {
		return "", err
	}
	if ok {
		return d.SQL(expr, flavour, postgis.Output{JSON: true, Precision: digits}), nil
	}
	return d.SQL(expr, flavour, postgis.Output{JSON: true}), nil
}

// derivedFor matches an accessor name ("area", "geometry_type",
// "GeometryType") against the pdbcore accessor table.
func derivedFor(accessor string) (postgis.Derived, bool) {
	want := strings.ToLower(strings.ReplaceAll(accessor, "_", ""))
	for _, d := range postgis.Deriveds() {
		if strings.ToLower(d.Suffix) == want {
			return d, true
		}
	}
	return postgis.Derived{}, false
}

// computedJSON compiles a computed column: the row-type function called with
// an explicit ROW(...)::table cast, which works over any row source — a table
// scan, a function row source, or a mutation RETURNING CTE (whose whole-row
// variable is an anonymous record the function would reject). Set-returning
// functions aggregate into an array (SETOF <scalar>) or an array of fully
// projected rows (SETOF <table>).
func (s *stmt) computedJSON(c *api.Computed, node *plan.Node, args map[string]any, alias string, depth int) (string, error) {
	fn := c.Function
	call := s.computedCallSQL(fn, c.Resource.Table, alias, args)
	ret := fnReturnColumn(fn)
	if fn.ReturnsSet {
		if c.SetOf != nil {
			if depth > s.maxDepth {
				return "", errUser(CodeDepthExceeded, "embed depth exceeds limit (%d)", s.maxDepth)
			}
			if node == nil {
				node = &plan.Node{Resource: c.SetOf, Star: true}
			} else if node.Resource == nil {
				n := *node
				n.Resource = c.SetOf
				node = &n
			}
			rowAlias := s.alias("t")
			jsonExpr, laterals, err := s.rowJSON(node, rowAlias, depth)
			if err != nil {
				return "", err
			}
			sub := s.alias("s")
			return fmt.Sprintf("(SELECT coalesce(json_agg(%s.data), '[]'::json) FROM (\n%s\n) %s)",
				sub,
				indent(fmt.Sprintf("SELECT %s AS data\nFROM %s %s%s", jsonExpr, call, rowAlias, joinLaterals(laterals))),
				sub), nil
		}
		elem := s.alias("v")
		rc := s.structuredReturn(fn)
		if rc == nil {
			return fmt.Sprintf("(SELECT coalesce(json_agg(%s), '[]'::json) FROM %s %s(v))", s.exprJSON(elem+".v", ret), call, elem), nil
		}
		ref, from := elem+".v", elem+"(v)"
		if !rc.IsArray {
			ref, from = elem, elem
		}
		v, err := s.typedJSON(ref, rc, depth-1)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("(SELECT coalesce(json_agg(%s), '[]'::json) FROM %s %s)", v, call, from), nil
	}
	if rc := s.structuredReturn(fn); rc != nil {
		sub := s.alias("a")
		v, err := s.typedJSON(sub+".v", rc, depth-1)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("(SELECT %s FROM (SELECT %s AS v%s) %s)", v, call, evalOnce, sub), nil
	}
	if ret.IsArray {
		if postgis.IsSpatial(ret.PGType) {
			sub := s.alias("a")
			return fmt.Sprintf("(SELECT %s FROM (SELECT %s AS v%s) %s)", s.spatialArrayJSON(sub+".v"), call, evalOnce, sub), nil
		}
		return "to_json(" + call + ")", nil
	}
	return s.exprJSON(call, ret), nil
}

// structuredReturn describes fn's return type as a column (domains
// resolved, api.ReturnColumn) when it is a composite or a table's row
// type, or an array of either; nil otherwise. Such values render through
// typedJSON.
func (s *stmt) structuredReturn(fn *introspect.Function) *introspect.Column {
	rc := api.ReturnColumn(s.catalog(), fn)
	if s.compositeFor(rc) == nil && api.RowTable(s.catalog(), rc) == nil {
		return nil
	}
	return rc
}

// rowParamSQL renders alias's row as an explicit ROW(...)::table value.
func rowParamSQL(t *introspect.Table, alias string) string {
	cols := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		cols[i] = colRef(alias, c.Name)
	}
	return "ROW(" + strings.Join(cols, ", ") + ")::" + tableRef(t)
}

// computedCallSQL renders a computed-column function called on the current
// row: the row is its first argument, the extra arguments present in args
// are bound as typed parameters and the rest are left to their DEFAULT. A
// required argument that is absent fails the request (missing_argument).
func (s *stmt) computedCallSQL(fn *introspect.Function, t *introspect.Table, alias string, args map[string]any) string {
	call, err := fn.CallSQL(func(a introspect.FuncArg) (string, bool, error) {
		if a.Name == fn.Args[0].Name {
			return rowParamSQL(t, alias), true, nil
		}
		v, ok := args[a.Name]
		if !ok {
			return "", false, nil
		}
		if v == nil {
			return "NULL::" + argTypeSQL(a, s.c.Built), true, nil
		}
		p, err := s.argParam(a, v)
		return p, true, err
	})
	var missing *introspect.MissingArgsError
	if errors.As(err, &missing) {
		s.fail(errUser(CodeMissingArgument, "computed column %q: missing required argument(s): %s", fn.Name, strings.Join(missing.Args, ", ")))
		return "NULL"
	}
	if err != nil {
		s.fail(fmt.Errorf("compile: computed column %s.%s: %w", fn.Schema, fn.Name, err))
		return "NULL"
	}
	return call
}

// fnReturnColumn describes a function's return type as a column so the
// scalar/array renderers apply the same representation fixes.
func fnReturnColumn(fn *introspect.Function) *introspect.Column {
	return &introspect.Column{
		Name:       fn.Name,
		PGType:     fn.ReturnType,
		TypeSchema: fn.ReturnTypeSchema,
		IsArray:    strings.HasPrefix(fn.ReturnType, "_"),
	}
}

// compositeFor resolves a column to its catalog composite type, or nil.
func (s *stmt) compositeFor(c *introspect.Column) *introspect.Composite {
	if c == nil || s.c.Built == nil || s.c.Built.Catalog == nil {
		return nil
	}
	return s.c.Built.Catalog.Composite(api.ColumnTypeSchema(c), strings.TrimPrefix(c.PGType, "_"))
}

// arrayJSON renders the array at ref as a JSON array of elem applied to
// each element, in order; NULL stays NULL. unnest(composite[]) in FROM
// expands a composite into columns, so the array is indexed by subscript
// to keep each element whole.
func (s *stmt) arrayJSON(ref string, elem func(ref string) (string, error)) (string, error) {
	e := s.alias("e")
	inner, err := elem("(" + ref + ")[" + e + ".o]")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("CASE WHEN %s IS NULL THEN NULL ELSE (SELECT coalesce(json_agg(%s ORDER BY %s.o), '[]'::json) FROM (SELECT generate_subscripts(%s, 1) AS o) %s) END",
		ref, inner, e, ref, e), nil
}

// compositeJSON renders a composite (or composite-array) value as a nested
// object with every attribute but rasters (api.RenderedFields). NULL
// detection uses the text representation because `row IS NULL` is also
// true for a row whose attributes are all NULL.
func (s *stmt) compositeJSON(ref string, comp *introspect.Composite, isArray bool, depth int) (string, error) {
	if depth > s.maxDepth {
		return "", errUser(CodeDepthExceeded, "embed depth exceeds limit (%d)", s.maxDepth)
	}
	if isArray {
		return s.arrayJSON(ref, func(elem string) (string, error) { return s.compositeJSON(elem, comp, false, depth) })
	}
	var pairs []string
	for _, f := range api.RenderedFields(comp) {
		expr, err := s.typedJSON("("+ref+")."+quoteIdent(f.Name), f, depth)
		if err != nil {
			return "", err
		}
		pairs = append(pairs, quoteLiteral(f.Name), expr)
	}
	return fmt.Sprintf("CASE WHEN (%s)::text IS NULL THEN NULL ELSE %s END", ref, buildJSONObject(pairs)), nil
}

// rowValueJSON renders a row (or row-array) value of table t nested in
// another value as the object select=* gives for t's resource: its
// readable columns under their keys, rendered recursively, so columns
// hidden from the resource (@omit read, contracts) and raster columns
// never appear. A table without a resource renders as null; the builder
// does not expose values that reach one.
func (s *stmt) rowValueJSON(ref string, t *introspect.Table, isArray bool, depth int) (string, error) {
	if depth > s.maxDepth {
		return "", errUser(CodeDepthExceeded, "embed depth exceeds limit (%d)", s.maxDepth)
	}
	r := s.c.Built.Resources[t.Schema+"."+t.Name]
	if r == nil {
		return "NULL::json", nil
	}
	if isArray {
		return s.arrayJSON(ref, func(elem string) (string, error) { return s.rowValueJSON(elem, t, false, depth) })
	}
	pairs := make([]string, 0, 2*len(r.Columns))
	for _, f := range r.Columns {
		expr, err := s.typedJSON("("+ref+")."+quoteIdent(f.Column.Name), f.Column, depth)
		if err != nil {
			return "", err
		}
		pairs = append(pairs, quoteLiteral(f.Key), expr)
	}
	return fmt.Sprintf("CASE WHEN (%s)::text IS NULL THEN NULL ELSE %s END", ref, buildJSONObject(pairs)), nil
}

// embedNode returns the projection node of an embed (nil select inside the
// parentheses means every column of the related resource).
func embedNode(e *plan.Embed) *plan.Node {
	if e.Node == nil {
		return &plan.Node{Resource: e.Relation.To, Star: true}
	}
	if e.Node.Resource == nil {
		n := *e.Node
		n.Resource = e.Relation.To
		return &n
	}
	return e.Node
}

// oneEmbed compiles a to-one embed: one lateral join fetching the
// referenced row's JSON (null when the FK is null or the embed filter
// excludes the row).
func (s *stmt) oneEmbed(e *plan.Embed, parentAlias string, depth int) (string, string, error) {
	rel := e.Relation
	node := embedNode(e)
	alias := s.alias("t")
	jsonExpr, laterals, err := s.rowJSON(node, alias, depth)
	if err != nil {
		return "", "", err
	}
	conds := []string{s.joinConds(rel, alias, parentAlias)}
	more, err := s.parentConds(node, e.Filter, alias)
	if err != nil {
		return "", "", err
	}
	conds = append(conds, more...)
	latAlias := s.alias("l")
	lat := fmt.Sprintf("LEFT JOIN LATERAL (\n%s\n) %s ON true",
		indent(fmt.Sprintf("SELECT %s AS data\nFROM %s %s%s\nWHERE %s\nLIMIT 1",
			jsonExpr, s.sourceRef(rel.To.Table, alias), alias, joinLaterals(laterals), strings.Join(conds, " AND "))),
		latAlias)
	return latAlias + ".data", lat, nil
}

// manyEmbed compiles a to-many embed (backward, or forward over a PERIOD
// key): a lateral join aggregating the related rows' JSON into an array,
// with the embed's own filter, order and offset paging. The correlation is
// rendered by listInner once the child alias exists (a textual placeholder
// could collide with user JSON keys).
func (s *stmt) manyEmbed(e *plan.Embed, parentAlias string, depth int) (string, string, error) {
	rel := e.Relation
	corr := func(childAlias string) string { return s.joinConds(rel, childAlias, parentAlias) }
	inner, err := s.listInner(embedNode(e), e.Filter, e.Order, e.Page, corr, depth)
	if err != nil {
		return "", "", err
	}
	sub := s.alias("s")
	latAlias := s.alias("l")
	body := fmt.Sprintf("SELECT coalesce(json_agg(%s.data), '[]'::json) AS data\nFROM (\n%s\n) %s", sub, indent(inner), sub)
	lat := fmt.Sprintf("LEFT JOIN LATERAL (\n%s\n) %s ON true", indent(body), latAlias)
	return latAlias + ".data", lat, nil
}

// spreadEmbed compiles a spread embed into the members it hoists into the
// parent object and the lateral join producing their values (one column
// per member): a to-one spread selects the related row's values (all null
// without one), a to-many spread aggregates each value into an array over
// the related rows, in one pass so the arrays are correlated (same order,
// the embed's order= then its primary key).
func (s *stmt) spreadEmbed(e *plan.Embed, parentAlias string, depth int) (*pairList, string, error) {
	rel := e.Relation
	node := embedNode(e)
	var child *pairList
	project := func(alias string) (string, []string, error) {
		pl, laterals, err := s.rowPairs(node, alias, depth)
		if err != nil {
			return "", nil, err
		}
		child = pl
		cols := make([]string, len(pl.vals))
		for i, v := range pl.vals {
			cols[i] = v + " AS v" + strconv.Itoa(i)
		}
		if len(cols) == 0 {
			cols = []string{"NULL AS v"}
		}
		return strings.Join(cols, ", "), laterals, nil
	}
	latAlias := s.alias("l")
	var body string
	if rel.ToMany() {
		if node.Aggregates() {
			return nil, "", errUser(CodeInvalidSelect, "aggregate functions are not supported inside to-many spreads")
		}
		corr := func(childAlias string) string { return s.joinConds(rel, childAlias, parentAlias) }
		inner, err := s.listInnerWith(node, e.Filter, e.Order, e.Page, corr, project)
		if err != nil {
			return nil, "", err
		}
		sub := s.alias("s")
		aggs := make([]string, len(child.vals))
		for i := range child.vals {
			v := "v" + strconv.Itoa(i)
			aggs[i] = fmt.Sprintf("coalesce(json_agg(%s.%s), '[]'::json) AS %s", sub, v, v)
		}
		if len(aggs) == 0 {
			aggs = []string{"NULL AS v"}
		}
		body = fmt.Sprintf("SELECT %s\nFROM (\n%s\n) %s", strings.Join(aggs, ", "), indent(inner), sub)
	} else {
		alias := s.alias("t")
		cols, laterals, err := project(alias)
		if err != nil {
			return nil, "", err
		}
		conds := []string{s.joinConds(rel, alias, parentAlias)}
		more, err := s.parentConds(node, e.Filter, alias)
		if err != nil {
			return nil, "", err
		}
		conds = append(conds, more...)
		body = fmt.Sprintf("SELECT %s\nFROM %s %s%s\nWHERE %s\nLIMIT 1",
			cols, s.sourceRef(rel.To.Table, alias), alias, joinLaterals(laterals), strings.Join(conds, " AND "))
	}
	for i := range child.vals {
		child.vals[i] = latAlias + ".v" + strconv.Itoa(i)
	}
	return child, fmt.Sprintf("LEFT JOIN LATERAL (\n%s\n) %s ON true", indent(body), latAlias), nil
}

// listInner builds `SELECT <json> AS data FROM ... WHERE ... ORDER BY ...
// LIMIT/OFFSET` for an embedded list. corr, when set, renders the condition
// correlating the subquery to a parent row given the child alias.
func (s *stmt) listInner(node *plan.Node, filter plan.Expr, order []plan.OrderTerm, page plan.Page, corr func(childAlias string) string, depth int) (string, error) {
	if node.Aggregated() {
		return s.aggListInner(node, filter, order, page, corr, depth)
	}
	return s.listInnerWith(node, filter, order, page, corr, func(alias string) (string, []string, error) {
		jsonExpr, laterals, err := s.rowJSON(node, alias, depth)
		return jsonExpr + " AS data", laterals, err
	})
}

// listInnerWith is listInner with the select list rendered by project over
// the scan alias. Rows skipped by an offset compute no fields, and embeds
// run once per returned row rather than for every row the sort reads: both
// apply to a subquery that has cut the page.
func (s *stmt) listInnerWith(node *plan.Node, filter plan.Expr, order []plan.OrderTerm, page plan.Page, corr func(childAlias string) string, project func(alias string) (string, []string, error)) (string, error) {
	t := node.Resource.Table
	alias := s.alias("t")
	selectList, laterals, err := project(alias)
	if err != nil {
		return "", err
	}
	var extra []string
	if corr != nil {
		extra = append(extra, corr(alias))
	}
	where, err := s.whereClause(node, filter, alias, extra)
	if err != nil {
		return "", err
	}
	orderSQL := s.renderOrder(s.orderTerms(t, order), alias, false)
	limit, err := s.embedLimit(page)
	if err != nil {
		return "", err
	}
	pageSQL := "\nLIMIT " + strconv.Itoa(limit)
	if page.Offset > 0 {
		pageSQL += "\nOFFSET " + s.param(page.Offset)
	}
	if len(laterals) == 0 && page.Offset == 0 {
		return fmt.Sprintf("SELECT %s\nFROM %s %s%s%s%s", selectList, s.sourceRef(t, alias), alias, where, orderSQL, pageSQL), nil
	}
	refs := pageColumns(t, alias, selectList+joinLaterals(laterals))
	if len(refs) == 0 {
		refs = []string{"1"}
	}
	cut := fmt.Sprintf("SELECT %s\nFROM %s %s%s%s%s", strings.Join(refs, ", "), s.sourceRef(t, alias), alias, where, orderSQL, pageSQL)
	return fmt.Sprintf("SELECT %s\nFROM (\n%s\n) %s%s", selectList, indent(cut), alias, joinLaterals(laterals)), nil
}

// embedLimit resolves an embed's page size: the cap when absent, rejected
// (never clamped) when above it; an explicit 0 selects no rows.
func (s *stmt) embedLimit(page plan.Page) (int, error) {
	if !page.LimitSet && page.Limit <= 0 {
		return s.maxPageSize, nil
	}
	if page.Limit > s.maxPageSize {
		return 0, errPageSize(page.Limit, s.maxPageSize)
	}
	return page.Limit, nil
}
