-- request: GET /api/kb/sites?select=id,~loc_earth_distance&order=loc.earth_distance&~latlon=51.5,-0.12&limit=10
SELECT json_build_object('has_next', coalesce(bool_or(s2.__rn > $5), false), 'has_prev', false, 'first', (json_agg(s2.__key ORDER BY s2.__rn ASC) FILTER (WHERE s2.__rn <= $5))->0, 'last', (json_agg(s2.__key ORDER BY s2.__rn ASC) FILTER (WHERE s2.__rn <= $5))->-1, 'n', count(*) FILTER (WHERE s2.__rn <= $5), 'rows', coalesce(json_agg(s2.data ORDER BY s2.__rn ASC) FILTER (WHERE s2.__rn <= $5), '[]'::json)) AS data
FROM (
  SELECT v1.*, t0.__rn
  FROM (
    SELECT t0."id", t0."loc", row_number() OVER (ORDER BY (t0."loc") OPERATOR("ext".<->) "ext".ll_to_earth($3::float8, $4::float8) ASC, t0."id" ASC) AS __rn
    FROM "kb"."sites" t0
    ORDER BY (t0."loc") OPERATOR("ext".<->) "ext".ll_to_earth($3::float8, $4::float8) ASC, t0."id" ASC
    LIMIT 11
  ) t0
  LEFT JOIN LATERAL (
    SELECT json_build_object('id', t0."id", '~loc_earth_distance', "ext".earth_distance((t0."loc"), "ext".ll_to_earth($1::float8, $2::float8))) AS data, jsonb_build_array(t0."id") AS __key
    WHERE t0.__rn <= 10 OFFSET 0
  ) v1 ON true
) s2
-- args: [51.5,-0.12,51.5,-0.12,10]
