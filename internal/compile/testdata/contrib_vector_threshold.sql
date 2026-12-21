-- request: GET /api/kb/embeddings?select=id,~emb_cosine_distance&emb=cosine_distance_lt.0.25&or=(emb.l2_distance_lt.2,emb.not.negative_inner_product_lt.-1)&order=emb.cosine_distance&~vec=%5B1%2C0.5%2C-2%5D&limit=5
SELECT json_build_object('has_next', coalesce(bool_or(s2.__rn > $9), false), 'has_prev', false, 'first', (json_agg(s2.__key ORDER BY s2.__rn ASC) FILTER (WHERE s2.__rn <= $9))->0, 'last', (json_agg(s2.__key ORDER BY s2.__rn ASC) FILTER (WHERE s2.__rn <= $9))->-1, 'n', count(*) FILTER (WHERE s2.__rn <= $9), 'rows', coalesce(json_agg(s2.data ORDER BY s2.__rn ASC) FILTER (WHERE s2.__rn <= $9), '[]'::json)) AS data
FROM (
  SELECT v1.*, t0.__rn
  FROM (
    SELECT t0."id", t0."emb", row_number() OVER (ORDER BY (t0."emb") OPERATOR("ext".<=>) $2::"ext".vector ASC, t0."id" ASC) AS __rn
    FROM "kb"."embeddings" t0
    WHERE ((t0."emb") OPERATOR("ext".<=>) $3::"ext".vector) < $4::float8 AND (((t0."emb") OPERATOR("ext".<->) $5::"ext".vector) < $6::float8 OR NOT (((t0."emb") OPERATOR("ext".<#>) $7::"ext".vector) < $8::float8))
    ORDER BY (t0."emb") OPERATOR("ext".<=>) $2::"ext".vector ASC, t0."id" ASC
    LIMIT 6
  ) t0
  LEFT JOIN LATERAL (
    SELECT json_build_object('id', t0."id", '~emb_cosine_distance', (t0."emb") OPERATOR("ext".<=>) $1::"ext".vector) AS data, jsonb_build_array(t0."id") AS __key
    WHERE t0.__rn <= 5 OFFSET 0
  ) v1 ON true
) s2
-- args: ["[1,0.5,-2]","[1,0.5,-2]","[1,0.5,-2]",0.25,"[1,0.5,-2]",2,"[1,0.5,-2]",-1,5]
