-- request: GET /api/places?order=id
SELECT json_build_object('has_next', coalesce(bool_or(s2.__rn > $1), false), 'has_prev', false, 'first', (json_agg(s2.__key ORDER BY s2.__rn ASC) FILTER (WHERE s2.__rn <= $1))->0, 'last', (json_agg(s2.__key ORDER BY s2.__rn ASC) FILTER (WHERE s2.__rn <= $1))->-1, 'n', count(*) FILTER (WHERE s2.__rn <= $1), 'rows', json_build_object('type', 'FeatureCollection', 'features', coalesce(json_agg(s2.data ORDER BY s2.__rn ASC) FILTER (WHERE s2.__rn <= $1), '[]'::json))) AS data
FROM (
  SELECT v1.*, t0.__rn
  FROM (
    SELECT t0."id", t0."owner_id", t0."name", t0."location", t0."area", row_number() OVER (ORDER BY t0."id" ASC) AS __rn
    FROM "public"."places" t0
    ORDER BY t0."id" ASC
    LIMIT 101
  ) t0
  LEFT JOIN LATERAL (
    SELECT json_build_object('type', 'Feature', 'geometry', ST_AsGeoJSON(t0."location")::json, 'properties', json_build_object('id', t0."id", 'owner_id', t0."owner_id", 'name', t0."name", 'area', ST_AsGeoJSON(t0."area")::json)) AS data, jsonb_build_array(t0."id") AS __key
    WHERE t0.__rn <= 100 OFFSET 0
  ) v1 ON true
) s2
-- args: [100]
