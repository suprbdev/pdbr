// Package compile turns a plan.Request into exactly one parameterized SQL
// statement whose single json column `data` is the response body (or a
// small wrapper object around it, see Shape). Selections become
// json_build_object trees, embeds LEFT JOIN LATERAL subqueries, lists
// json_agg — the database returns the response JSON directly and there is
// no N+1 to paper over. Values only ever travel as parameters: the SQL text
// is a pure function of the request shape (FuzzFilter).
package compile

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/suprbdev/pdbcore/introspect"
	"github.com/suprbdev/pdbcore/postgis"

	"github.com/suprbdev/pdbr/internal/api"
	"github.com/suprbdev/pdbr/internal/plan"
)

// Shape tells the exec layer what the statement's `data` column holds and
// how to unwrap it into the client body.
type Shape string

const (
	// ShapeRow: data is the client JSON object verbatim; zero rows means 404.
	ShapeRow Shape = "row"
	// ShapeRowEtag: data is {"etag": "<md5 hex>", "row": {...}}, row last;
	// zero rows means 404. exec sets `ETag: W/"<etag>"`, answers 304 when
	// If-None-Match matches, and writes row as the body.
	ShapeRowEtag Shape = "row_etag"
	// ShapePage: data is
	//
	//	{"has_next": bool, "has_prev": bool,
	//	 "first": [pk...] | null, "last": [pk...] | null,   -- only when Statement.Cursors
	//	 "total": n,                                          -- only when Statement.Total
	//	 "n": count, "rows": [...]}
	//
	// rows is the client body (already in the requested order) and always
	// the last member, so exec can hand its bytes to the response without
	// decoding them; n is the number of rows (Content-Range). has_next /
	// has_prev say whether a page exists after / before this one under the
	// current paging mode. first / last are the primary-key values of the
	// first / last row in rows (JSON arrays, decode with UseNumber): pass
	// them to plan.EncodeCursor for X-Prev-Cursor (when has_prev) and
	// X-Next-Cursor (when has_next). total feeds X-Total-Count and the
	// Content-Range total.
	ShapePage Shape = "page"
	// ShapeScalar: data is the client JSON value verbatim — an RPC scalar,
	// composite object, single table row (object or null) or a SETOF
	// scalar/composite array. exec answers 200 with the value; zero rows
	// (never produced by these statements) render as null.
	ShapeScalar Shape = "scalar"
	// ShapeVoid: the statement called a void function; data is a constant.
	// exec answers 204 without a body.
	ShapeVoid Shape = "void"
	// ShapeJWT / ShapeJWTSet: data is the raw claims object (or array of
	// claims objects) of an auth.mint_type-returning function; exec signs
	// each into a JWT string via pdbcore/jwtmint (null stays null).
	ShapeJWT    Shape = "jwt"
	ShapeJWTSet Shape = "jwt_set"
	// ShapeMutRow: data is the mutated row's client JSON verbatim (keyed
	// PATCH/DELETE with return=representation and no If-Match); zero rows
	// means 404. exec answers 200.
	ShapeMutRow Shape = "mut_row"
	// ShapeMutList: data is the client JSON array of a bulk POST / PUT
	// (always emitted, '[]' when nothing was written). exec answers 201 for
	// POST and 200 for PUT.
	ShapeMutList Shape = "mut_list"
	// ShapeMutWrap: data is a wrapper whose members depend on the request,
	// row (when present) last:
	//
	//	{"found": bool,          -- If-Match: the row exists (cur CTE); absent otherwise
	//	 "inserted": bool,       -- single-object PUT: xmax = 0 (fresh insert)
	//	 "key": [pk],            -- single POST/PUT on a single-column-PK table (Location)
	//	 "n": int,               -- return=minimal without If-Match: rows written
	//	 "row": obj | null}      -- the client JSON (or true under return=minimal with If-Match)
	//
	// exec: found == false -> 404; row null with found == true -> 412
	// etag_mismatch; row null otherwise (or n == 0) -> 404; status 201 for
	// POST and for PUT with inserted, else 200 (204 under return=minimal,
	// which never carries a body); Location on 201 from key.
	ShapeMutWrap Shape = "mut_wrap"
	// ShapeMutBulk: data is {"n": int, "rows": [...]} for a PATCH or DELETE
	// on a list route (rows filtered by the query string); rows is absent
	// under return=minimal. exec answers 200 with rows (an empty array when
	// nothing matched — never 404) or 204 under return=minimal.
	ShapeMutBulk Shape = "mut_bulk"
)

// Statement is one compiled SQL statement. It always returns one row with
// one json column named `data` (zero rows for missed single-row lookups).
type Statement struct {
	SQL  string
	Args []any
	// Mutation drives the transaction policy and the read-only gate.
	Mutation bool
	// Shape says how exec unwraps data (see Shape).
	Shape Shape
	// Cursors reports that a ShapePage wrapper carries first/last key arrays
	// (keyset-capable resource).
	Cursors bool
	// Total reports that a ShapePage wrapper carries total.
	Total bool
}

// Request is the compiler input.
type Request struct {
	Plan  *plan.Request
	Built *api.Built
	// MaxEmbedDepth is limits.max_depth (<= 0: 5).
	MaxEmbedDepth int
	// MaxPageSize is limits.max_page_size: the largest accepted limit and the
	// default when the plan carries none (<= 0: 100).
	MaxPageSize int
}

// Func compiles one request; CompileHook plugins wrap it middleware-style.
type Func func(ctx context.Context, req *Request) (*Statement, error)

// Compiler is the core compiler over a built API model.
type Compiler struct {
	Built *api.Built
}

// New creates a Compiler.
func New(b *api.Built) *Compiler { return &Compiler{Built: b} }

const (
	defaultMaxEmbedDepth = 5
	defaultMaxPageSize   = 100
)

// Compile dispatches on the request kind: (Method, Key != nil, RPC != nil).
func (c *Compiler) Compile(_ context.Context, req *Request) (*Statement, error) {
	if req == nil || req.Plan == nil {
		return nil, fmt.Errorf("compile: nil request")
	}
	s := c.newStmt(req, &ParamSet{})
	p := req.Plan
	switch {
	case p.RPC != nil:
		return s.finish(s.rpc())
	case p.Resource == nil:
		return nil, fmt.Errorf("compile: request has neither resource nor rpc")
	}
	switch p.Method {
	case plan.GET, plan.HEAD, "":
		if p.Key != nil {
			return s.finish(s.rowByKey())
		}
		return s.finish(s.list())
	case plan.POST, plan.PUT, plan.PATCH, plan.DELETE:
		return s.finish(s.mutation())
	}
	return nil, fmt.Errorf("compile: unsupported method %q", p.Method)
}

func (c *Compiler) newStmt(req *Request, ps *ParamSet) *stmt {
	s := &stmt{c: c, req: req, plan: req.Plan, ps: ps, maxDepth: req.MaxEmbedDepth, maxPageSize: req.MaxPageSize}
	if s.maxDepth <= 0 {
		s.maxDepth = defaultMaxEmbedDepth
	}
	if s.maxPageSize <= 0 {
		s.maxPageSize = defaultMaxPageSize
	}
	return s
}

// stmt carries per-statement state: the parameter list and an alias counter.
type stmt struct {
	c           *Compiler
	req         *Request
	plan        *plan.Request
	ps          *ParamSet
	aliasN      int
	maxDepth    int
	maxPageSize int
	// vis remaps "schema.table" to a visibility CTE in a mutation response
	// (the table as it stands after the statement, which a plain table scan
	// could not see within one snapshot); visOrder lists them in the order
	// they were first read.
	vis      map[string]*visSource
	visOrder []*visSource
	visN     int
	// rootSource, when set, replaces the root table scan of a list with a
	// set-returning function call (RPC SETOF <table>); cursors are off since
	// function output has no keyset.
	rootSource string
	// geoKey is the response key of the root select item rendered as a
	// Feature geometry; its key is never a member of the properties object,
	// so it must not claim a bind parameter.
	geoKey *string
	// deferred holds the first error raised from a helper with no error
	// return (order rendering and the spatial builders it calls); Compile
	// surfaces it so a bad value never reaches the database.
	deferred error
	// guards are the GuardSQL conditions of a plugin chain (MutationChain).
	guards []string
}

func (s *stmt) fail(err error) {
	if s.deferred == nil {
		s.deferred = err
	}
}

func (s *stmt) finish(st *Statement, err error) (*Statement, error) {
	if err != nil {
		return nil, err
	}
	if s.deferred != nil {
		return nil, s.deferred
	}
	return st, nil
}

func (s *stmt) param(v any) string { return s.ps.Add(v) }

func (s *stmt) alias(prefix string) string {
	a := prefix + strconv.Itoa(s.aliasN)
	s.aliasN++
	return a
}

// sourceRef resolves the SQL row source for a table read under alias,
// honouring the visibility CTEs of a mutation response: the first read of
// one names it, and every read records its alias so the CTE can project
// exactly the columns the statement references.
func (s *stmt) sourceRef(t *introspect.Table, alias string) string {
	v, ok := s.vis[t.Schema+"."+t.Name]
	if !ok {
		return tableRef(t)
	}
	if v.name == "" {
		if v.root {
			v.name = visCTE
		} else {
			s.visN++
			v.name = visCTE + "_" + strconv.Itoa(s.visN)
		}
		s.visOrder = append(s.visOrder, v)
	}
	v.aliases = append(v.aliases, alias)
	return v.name
}

// rootRef is sourceRef for the root list scan, honouring rootSource.
func (s *stmt) rootRef(t *introspect.Table, alias string) string {
	if s.rootSource != "" {
		return s.rootSource
	}
	return s.sourceRef(t, alias)
}

func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// quoteLiteral renders s as a SQL string literal that reads the same
// whatever standard_conforming_strings is set to: a backslash switches to
// an escape string (E'...') with the backslashes doubled.
func quoteLiteral(s string) string {
	q := strings.ReplaceAll(s, "'", "''")
	if strings.Contains(q, `\`) {
		return `E'` + strings.ReplaceAll(q, `\`, `\\`) + "'"
	}
	return "'" + q + "'"
}

func tableRef(t *introspect.Table) string {
	return quoteIdent(t.Schema) + "." + quoteIdent(t.Name)
}

func colRef(alias string, col string) string {
	return alias + "." + quoteIdent(col)
}

func joinLaterals(laterals []string) string {
	if len(laterals) == 0 {
		return ""
	}
	return "\n" + strings.Join(laterals, "\n")
}

func indent(sql string) string {
	return "  " + strings.ReplaceAll(sql, "\n", "\n  ")
}

// rootNode returns the projection node for the root resource (nil select
// means every column).
func (s *stmt) rootNode() *plan.Node {
	if s.plan.Select != nil {
		n := *s.plan.Select
		if n.Resource == nil {
			n.Resource = s.plan.Resource
		}
		return &n
	}
	return &plan.Node{Resource: s.plan.Resource, Star: true}
}

// ---- single row ----

// rowByKey compiles GET /{t}/{pk} and /{t}/by/{cols}/{vals}: the row JSON
// (or the {etag,row} wrapper) over the resource filtered by the key columns
// in constraint order. Zero rows surface as 404 in exec.
func (s *stmt) rowByKey() (*Statement, error) {
	r := s.plan.Resource
	key := s.plan.Key
	if key == nil || key.Constraint == nil {
		return nil, fmt.Errorf("compile: row request without key")
	}
	if len(key.Values) != len(key.Constraint.Columns) {
		return nil, errUser(CodeInvalidParameter, "key has %d values, want %d", len(key.Values), len(key.Constraint.Columns))
	}
	alias := s.alias("t")
	jsonExpr, laterals, err := s.rootJSON(s.rootNode(), alias)
	if err != nil {
		return nil, err
	}
	conds, err := s.keyConds(r.Table, key.Constraint.Columns, key.Values, alias)
	if err != nil {
		return nil, err
	}
	extra, err := s.parentConds(s.rootNode(), s.plan.Filter, alias)
	if err != nil {
		return nil, err
	}
	conds = append(conds, extra...)
	from := fmt.Sprintf("FROM %s %s%s\nWHERE %s\nLIMIT 1",
		s.sourceRef(r.Table, alias), alias, joinLaterals(laterals), strings.Join(conds, " AND "))
	if !s.etagWanted() {
		return &Statement{SQL: "SELECT " + jsonExpr + " AS data\n" + from, Args: s.ps.Args(), Shape: ShapeRow}, nil
	}
	hash, err := s.rowHashSQL(r, alias)
	if err != nil {
		return nil, err
	}
	repr := "md5(__q.data::text)"
	if s.plan.Accept == plan.AcceptGeoJSON {
		repr = "md5('application/geo+json' || __q.data::text)"
	}
	sql := fmt.Sprintf("SELECT json_build_object('etag', __q.h || '.' || %s, 'row', __q.data) AS data\nFROM (\n%s\n) __q",
		repr, indent(fmt.Sprintf("SELECT %s AS h, %s AS data\n%s", hash, jsonExpr, from)))
	return &Statement{SQL: sql, Args: s.ps.Args(), Shape: ShapeRowEtag}, nil
}

// rowHashSQL renders the row half of the ETag, the part If-Match compares,
// over alias: md5 of the resource's select=* projection. Only what a reader
// of the row sees reaches it: hidden columns, hidden attributes of
// composite and domain values and raster columns are never projected, so
// the ETag reveals neither their values nor their changes.
func (s *stmt) rowHashSQL(r *api.Resource, alias string) (string, error) {
	expr, laterals, err := s.rowJSON(&plan.Node{Resource: r, Star: true}, alias, 0)
	if err != nil {
		return "", err
	}
	if len(laterals) > 0 {
		return "", fmt.Errorf("compile: the row hash of %s needs a lateral join", r.Path)
	}
	return "md5((" + expr + ")::text)", nil
}

func (s *stmt) etagWanted() bool {
	return s.c.Built != nil && s.c.Built.Options.Etags && s.plan.Resource.Etag
}

// keyConds builds `alias."col" = $n` per key column.
func (s *stmt) keyConds(t *introspect.Table, cols []string, vals []any, alias string) ([]string, error) {
	conds := make([]string, len(cols))
	for i, name := range cols {
		col := t.Column(name)
		if col == nil {
			return nil, fmt.Errorf("compile: key column %q not found on %s", name, t.Name)
		}
		conds[i] = s.keyEqSQL(col, colRef(alias, name), s.param(coerceInput(col, vals[i])))
	}
	return conds, nil
}

// ---- list ----

// list compiles GET /{t}: the ShapePage wrapper over one paginated scan.
//
// The inner scan fetches limit+1 rows so has_next is exact in the paging
// direction; __rn numbers rows in the emitted order (the window carries the
// same ORDER BY as the scan — a bare OVER () is evaluated below the sort node
// and would follow plan-dependent scan order), and the outer aggregate trims
// the detection row with a FILTER on __rn. `before` reverses the scan and the
// outer aggregate re-reverses, so rows is always in the requested order.
// The selection is computed only for the rows returned: when it has embeds
// or costly fields, or the scan skips rows (offset=, distinct=), the page is
// cut in a subquery reading only the columns the selection needs, and fields
// and embed laterals run on its rows. A costly selection (costlySelection)
// also leaves out the detection row. LIMIT is a literal, which lets
// PostgreSQL reuse a generic plan for the prepared statement. A limit=0 page
// is count-only: the selection is still compiled (so it is validated) but
// not emitted, and the look-ahead row that decides has_next projects nothing
// and runs no embed.
func (s *stmt) list() (*Statement, error) {
	r := s.plan.Resource
	t := r.Table
	node := s.rootNode()
	if node.Aggregated() {
		if s.plan.Accept == plan.AcceptGeoJSON {
			return nil, errNotAcceptable("application/geo+json cannot represent aggregate results")
		}
		return s.aggList(node)
	}
	pp, err := s.planPage(r, s.plan.Page)
	if err != nil {
		return nil, err
	}
	if s.rootSource != "" {
		if pp.hasAfter || pp.hasBefore {
			return nil, errUser(CodeKeysetUnsupported, "set-returning functions support only limit/offset paging")
		}
		pp.keyset = false
	}
	dcols := s.plan.Distinct
	if len(dcols) > 0 {
		// DISTINCT ON changes row identity, so cursors over base rows no
		// longer address result rows: offset paging only, no cursors.
		if pp.hasAfter || pp.hasBefore {
			return nil, errUser(CodeKeysetUnsupported, "distinct supports only limit/offset paging")
		}
		pp.keyset = false
	}

	alias := s.alias("t")
	mark := len(s.ps.args)
	jsonExpr, laterals, err := s.rootJSON(node, alias)
	if err != nil {
		return nil, err
	}
	costly := costlySelection(node)
	if pp.limit == 0 {
		s.ps.args = s.ps.args[:mark]
		jsonExpr, laterals, costly = "NULL::json", nil, false
	}
	terms := s.reorderForDistinct(s.orderTerms(t, s.plan.Order), dcols)
	selectCols := []string{jsonExpr + " AS data"}
	if pp.keyset {
		selectCols = append(selectCols, keyArraySQL(t, alias)+" AS __key")
	}
	rnName := "__rn"
	if len(dcols) > 0 {
		// The window numbers pre-distinct rows, leaving gaps; a wrapper
		// below renumbers the survivors, counted from before OFFSET.
		rnName = "__rn0"
	}
	orderSQL := s.renderOrder(terms, alias, pp.reversed)
	rn := "row_number() OVER (" + strings.TrimPrefix(orderSQL, "\n") + ") AS " + rnName

	var conds []string
	if pp.hasAfter {
		vals, err := s.anchorVals(t, terms, pp.afterKeys)
		if err != nil {
			return nil, err
		}
		conds = append(conds, s.keysetPredicate(alias, vals, terms, false))
	}
	if pp.hasBefore {
		vals, err := s.anchorVals(t, terms, pp.beforeKeys)
		if err != nil {
			return nil, err
		}
		conds = append(conds, s.keysetPredicate(alias, vals, terms, true))
	}
	where, err := s.whereClause(node, s.plan.Filter, alias, conds)
	if err != nil {
		return nil, err
	}
	limit, last, skipped := "\nLIMIT "+strconv.Itoa(pp.limit+1), strconv.Itoa(pp.limit), ""
	if pp.offset > 0 {
		offset := s.param(pp.offset)
		skipped = offset + "::bigint + "
		limit += "\nOFFSET " + offset
		last = "(" + last + " + " + offset + "::bigint)"
	}
	distinct := ""
	if len(dcols) > 0 {
		refs := make([]string, len(dcols))
		for i, c := range dcols {
			refs[i] = colRef(alias, c.Name)
		}
		distinct = "DISTINCT ON (" + strings.Join(refs, ", ") + ") "
	}
	var inner string
	if costly || len(laterals) > 0 || distinct != "" || pp.limit > 0 && pp.offset > 0 {
		refs := pageColumns(t, alias, strings.Join(selectCols, ", ")+joinLaterals(laterals))
		page := fmt.Sprintf("SELECT %s%s\nFROM %s %s%s%s%s",
			distinct, strings.Join(append(refs, rn), ", "), s.rootRef(t, alias), alias, where, orderSQL, limit)
		if distinct != "" {
			w := s.alias("d")
			page = fmt.Sprintf("SELECT %s.*, %srow_number() OVER (ORDER BY %s.__rn0) AS __rn\nFROM (\n%s\n) %s",
				w, skipped, w, indent(page), w)
		}
		if costly {
			selectCols, laterals = s.pageRowsOnly(selectCols, laterals, alias+".__rn <= "+last)
		}
		selectCols = append(selectCols, alias+".__rn")
		inner = fmt.Sprintf("SELECT %s\nFROM (\n%s\n) %s%s",
			strings.Join(selectCols, ", "), indent(page), alias, joinLaterals(laterals))
	} else {
		selectCols = append(selectCols, rn)
		inner = fmt.Sprintf("SELECT %s\nFROM %s %s%s%s%s",
			strings.Join(selectCols, ", "), s.rootRef(t, alias), alias, where, orderSQL, limit)
	}

	count := func() (string, error) { return s.totalSQL(node, dcols) }
	return s.pageEnvelope(inner, pp, count)
}

// pageColumns renders the columns of t that sql reads through alias.
func pageColumns(t *introspect.Table, alias, sql string) []string {
	cols := referencedColumns(t, sql, []string{alias})
	refs := make([]string, len(cols))
	for i, c := range cols {
		refs[i] = colRef(alias, c)
	}
	return refs
}

// pageRowsOnly wraps the select list cols and its laterals into one lateral
// that computes them only for the rows cond, a condition on the outer row,
// holds for; the others get NULLs. The condition does not depend on the
// lateral's own rows, so PostgreSQL checks it before running any of them,
// provided the subquery is not pulled up into the join (see evalOnce).
func (s *stmt) pageRowsOnly(cols, laterals []string, cond string) (outerCols, outerLaterals []string) {
	from := ""
	if len(laterals) > 0 {
		from = "\nFROM (SELECT) " + s.alias("o") + joinLaterals(laterals)
	}
	v := s.alias("v")
	body := "SELECT " + strings.Join(cols, ", ") + from + "\nWHERE " + cond + evalOnce
	return []string{v + ".*"}, []string{fmt.Sprintf("LEFT JOIN LATERAL (\n%s\n) %s ON true", indent(body), v)}
}

// costlySelection reports whether computing node for one row more is worth
// avoiding at the price of a subquery per row (see pageRowsOnly). Reading
// columns, of the row or of the single row an embed leads to, is not;
// GeoJSON is, except for points.
func costlySelection(node *plan.Node) bool {
	costly := func(c *introspect.Column) bool {
		return postgis.IsSpatial(c.PGType) && (c.Spatial == nil || c.Spatial.Subtype != introspect.SpatialPoint || c.IsArray)
	}
	return node.Star && slices.ContainsFunc(node.Resource.Columns, func(f *api.Field) bool { return costly(f.Column) }) ||
		slices.ContainsFunc(node.Fields, func(f plan.FieldSel) bool { return f.Column == nil || costly(f.Column) }) ||
		slices.ContainsFunc(node.Embeds, func(e plan.Embed) bool {
			return e.Relation == nil || e.Relation.ToMany() || costlySelection(embedNode(&e))
		})
}

// pageEnvelope wraps a page scan (rows carrying data, __rn and, under
// keyset paging, __key; limit+1 of them) into the ShapePage object; count
// renders the total when the plan asks for one.
func (s *stmt) pageEnvelope(inner string, pp pagePlan, count func() (string, error)) (*Statement, error) {
	sub := s.alias("s")
	aggOrder := " ORDER BY " + sub + ".__rn ASC"
	if pp.reversed {
		aggOrder = " ORDER BY " + sub + ".__rn DESC"
	}
	// __rn numbers rows before OFFSET trims, so survivors of
	// `LIMIT limit+1 OFFSET offset` carry __rn in [offset+1, offset+limit+1]:
	// the trim threshold is offset+limit.
	trim := s.param(pp.offset + pp.limit)
	aggFilter := " FILTER (WHERE " + sub + ".__rn <= " + trim + ")"
	agg := func(expr string) string {
		return "json_agg(" + expr + aggOrder + ")" + aggFilter
	}
	exact := "coalesce(bool_or(" + sub + ".__rn > " + trim + "), false)"
	hasNext, hasPrev := exact, boolLit(pp.hasAfter || pp.offset > 0)
	if pp.reversed {
		// Exact in the paging direction; the anchor row exists on the other
		// side by definition.
		hasNext, hasPrev = "true", exact
	}
	pairs := []string{
		"'has_next'", hasNext,
		"'has_prev'", hasPrev,
	}
	if pp.keyset {
		pairs = append(pairs,
			"'first'", "("+agg(sub+".__key")+")->0",
			"'last'", "("+agg(sub+".__key")+")->-1")
	}
	if s.plan.Count {
		countSQL, err := count()
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, "'total'", countSQL)
	}
	pairs = append(pairs,
		"'n'", "count(*)"+aggFilter,
		"'rows'", s.featureCollection("coalesce("+agg(sub+".data")+", '[]'::json)"))
	sql := fmt.Sprintf("SELECT %s AS data\nFROM (\n%s\n) %s", buildJSONObject(pairs), indent(inner), sub)
	return &Statement{SQL: sql, Args: s.ps.Args(), Shape: ShapePage, Cursors: pp.keyset, Total: s.plan.Count}, nil
}

// CountPlannable reports whether a list request's total can come from the
// planner statistics (Prefer: count=planned|estimated): an unfiltered scan of
// a table or materialized view without row-level security (the statistic
// would reveal how many rows the policies hide), distinct=, !inner embeds
// or aggregate functions (the total counts groups).
// Anything else is counted exactly.
func CountPlannable(p *plan.Request) bool {
	if p == nil || p.RPC != nil || p.Resource == nil || p.Filter != nil || len(p.Distinct) > 0 || p.Resource.Table.RLSEnabled || p.Select.Aggregated() {
		return false
	}
	switch p.Resource.Table.Kind {
	case introspect.RelTable, introspect.RelMaterializedView:
	default:
		return false
	}
	return p.Select == nil || !hasInner(p.Select)
}

func hasInner(n *plan.Node) bool {
	for i := range n.Embeds {
		if n.Embeds[i].Inner {
			return true
		}
	}
	return false
}

// totalSQL renders the list total per Request.CountMode: planned reads
// pg_class.reltuples — summed over the leaf partitions of a partitioned
// table — and falls back to the exact count while any of them has never been
// analysed (reltuples = -1), for a leaf that is not a plain table, and for a
// legacy inheritance parent (its statistic excludes the children a scan
// returns); estimated counts exactly up to max_page_size rows and switches
// to the statistic above. The exact branches are uncorrelated subqueries,
// which PostgreSQL only evaluates when the CASE reaches them.
func (s *stmt) totalSQL(node *plan.Node, dcols []*introspect.Column) (string, error) {
	mode := s.plan.CountMode
	if mode != plan.CountPlanned && mode != plan.CountEstimated || !CountPlannable(s.plan) {
		return s.countSQL(node, dcols)
	}
	exact, err := s.countSQL(node, dcols)
	if err != nil {
		return "", err
	}
	t := s.plan.Resource.Table
	cls := s.alias("pc")
	leaf, tree := s.alias("pl"), s.alias("pt")
	leaves := fmt.Sprintf("(SELECT CASE WHEN bool_and(%s.relkind = 'r' AND %s.reltuples >= 0) THEN sum(%s.reltuples)::bigint END FROM pg_catalog.pg_partition_tree(%s.oid) %s JOIN pg_catalog.pg_class %s ON %s.oid = %s.relid WHERE %s.isleaf)",
		leaf, leaf, leaf, cls, tree, leaf, leaf, tree, tree)
	planned := fmt.Sprintf("(SELECT CASE WHEN %s.relkind = 'p' THEN coalesce(%s, %s) WHEN %s.relhassubclass OR %s.reltuples < 0 THEN %s ELSE %s.reltuples::bigint END FROM pg_catalog.pg_class %s WHERE %s.oid = %s::regclass)",
		cls, leaves, exact, cls, cls, exact, cls, cls, cls, quoteLiteral(tableRef(t)))
	if mode == plan.CountPlanned {
		return planned, nil
	}
	threshold := strconv.Itoa(s.maxPageSize)
	inner := s.alias("c")
	bounded := fmt.Sprintf("(SELECT count(*) FROM (SELECT 1 FROM %s %s LIMIT %s + 1) %s)", s.rootRef(t, inner), inner, threshold, s.alias("b"))
	est := s.alias("e")
	return fmt.Sprintf("(SELECT CASE WHEN %s.n <= %s THEN %s.n ELSE greatest(%s, %s + 1) END FROM (SELECT %s AS n%s) %s)",
		est, threshold, est, planned, threshold, bounded, evalOnce, est), nil
}

// countSQL renders the total-count subquery over the same FROM/WHERE (the
// filter is re-rendered against a fresh alias, so its parameters repeat).
// count(DISTINCT ...) would skip an all-NULL group that DISTINCT ON keeps, so
// distinct totals count over a DISTINCT subquery instead.
func (s *stmt) countSQL(node *plan.Node, dcols []*introspect.Column) (string, error) {
	t := s.plan.Resource.Table
	alias := s.alias("c")
	where, err := s.whereClause(node, s.plan.Filter, alias, nil)
	if err != nil {
		return "", err
	}
	where = strings.Replace(where, "\nWHERE ", " WHERE ", 1)
	if len(dcols) > 0 {
		refs := make([]string, len(dcols))
		for i, c := range dcols {
			refs[i] = colRef(alias, c.Name)
		}
		return fmt.Sprintf("(SELECT count(*) FROM (SELECT DISTINCT %s FROM %s %s%s) %s)",
			strings.Join(refs, ", "), s.rootRef(t, alias), alias, where, s.alias("c")), nil
	}
	return fmt.Sprintf("(SELECT count(*) FROM %s %s%s)", s.rootRef(t, alias), alias, where), nil
}

// keyArraySQL renders the primary key of alias's row as a jsonb array (the
// cursor payload minus the resource name).
func keyArraySQL(t *introspect.Table, alias string) string {
	cols := make([]string, len(t.PrimaryKey.Columns))
	for i, c := range t.PrimaryKey.Columns {
		cols[i] = colRef(alias, c)
	}
	return "jsonb_build_array(" + strings.Join(cols, ", ") + ")"
}

func boolLit(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// whereClause renders the WHERE clause for a scan of node's resource at
// alias: extra conditions first (correlation, keyset predicates), then the
// user filter, then the EXISTS restrictions of !inner embeds.
func (s *stmt) whereClause(node *plan.Node, filter plan.Expr, alias string, extra []string) (string, error) {
	conds := append([]string(nil), extra...)
	more, err := s.parentConds(node, filter, alias)
	if err != nil {
		return "", err
	}
	conds = append(conds, more...)
	if len(conds) == 0 {
		return "", nil
	}
	return "\nWHERE " + strings.Join(conds, " AND "), nil
}

// parentConds renders the predicates restricting node's own rows: the
// filter expression plus one EXISTS per !inner embed (recursively carrying
// the embed's filter and its own inner embeds).
func (s *stmt) parentConds(node *plan.Node, filter plan.Expr, alias string) ([]string, error) {
	var conds []string
	if filter != nil {
		cond, err := s.filterSQL(filter, alias)
		if err != nil {
			return nil, err
		}
		if cond != "" {
			conds = append(conds, cond)
		}
	}
	for i := range node.Embeds {
		e := &node.Embeds[i]
		if !e.Inner || e.Relation == nil {
			continue
		}
		cond, err := s.innerExists(e, alias)
		if err != nil {
			return nil, err
		}
		conds = append(conds, cond)
	}
	return conds, nil
}

// innerExists renders the parent-side restriction of a !inner embed:
// EXISTS over the related table with the same correlation and filter the
// lateral uses.
func (s *stmt) innerExists(e *plan.Embed, parentAlias string) (string, error) {
	rel := e.Relation
	sub := s.alias("r")
	conds := []string{s.joinConds(rel, sub, parentAlias)}
	child := e.Node
	if child == nil {
		child = &plan.Node{Resource: rel.To, Star: true}
	} else if child.Resource == nil {
		n := *child
		n.Resource = rel.To
		child = &n
	}
	more, err := s.parentConds(child, e.Filter, sub)
	if err != nil {
		return "", err
	}
	conds = append(conds, more...)
	return fmt.Sprintf("EXISTS (SELECT 1 FROM %s %s WHERE %s)", s.sourceRef(rel.To.Table, sub), sub, strings.Join(conds, " AND ")), nil
}

// joinConds renders the FK correlation between the embedded row at
// childAlias and the parent row at parentAlias from the FK's join pairs:
// equality — through the extension's operator for extension-owned key
// types (citext, ltree) — and range overlap (&&) for the period pair of a
// PERIOD key.
func (s *stmt) joinConds(rel *api.Relation, childAlias, parentAlias string) string {
	pairs := rel.FK.JoinPairs()
	parts := make([]string, len(pairs))
	for i, jp := range pairs {
		op := string(jp.Op)
		if jp.Op == introspect.JoinEqual {
			fkTable := rel.To.Table
			if rel.Forward {
				fkTable = rel.From.Table
			}
			if owner := s.owner(fkTable.Column(jp.Column)); owner != nil {
				op = owner.Operator("=")
			}
		}
		if rel.Forward {
			parts[i] = colRef(childAlias, jp.RefColumn) + " " + op + " " + colRef(parentAlias, jp.Column)
		} else {
			parts[i] = colRef(childAlias, jp.Column) + " " + op + " " + colRef(parentAlias, jp.RefColumn)
		}
	}
	return strings.Join(parts, " AND ")
}
