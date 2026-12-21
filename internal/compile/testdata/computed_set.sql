-- request: GET /api/users?select=id,tag_words&limit=2
SELECT json_build_object('has_next', coalesce(bool_or(s3.__rn > $1), false), 'has_prev', false, 'first', (json_agg(s3.__key ORDER BY s3.__rn ASC) FILTER (WHERE s3.__rn <= $1))->0, 'last', (json_agg(s3.__key ORDER BY s3.__rn ASC) FILTER (WHERE s3.__rn <= $1))->-1, 'n', count(*) FILTER (WHERE s3.__rn <= $1), 'rows', coalesce(json_agg(s3.data ORDER BY s3.__rn ASC) FILTER (WHERE s3.__rn <= $1), '[]'::json)) AS data
FROM (
  SELECT v2.*, t0.__rn
  FROM (
    SELECT t0."id", t0."email", t0."full_name", t0."mood", t0."settings", t0."tags", t0."balance", t0."created_at", t0."address", t0."prev_addresses", t0."moods", row_number() OVER (ORDER BY t0."id" ASC) AS __rn
    FROM "public"."users" t0
    ORDER BY t0."id" ASC
    LIMIT 3
  ) t0
  LEFT JOIN LATERAL (
    SELECT json_build_object('id', t0."id", 'tag_words', (SELECT coalesce(json_agg(v1.v), '[]'::json) FROM "public"."users_tag_words"("u" => ROW(t0."id", t0."email", t0."full_name", t0."mood", t0."settings", t0."tags", t0."balance", t0."created_at", t0."address", t0."prev_addresses", t0."moods")::"public"."users") v1(v))) AS data, jsonb_build_array(t0."id") AS __key
    WHERE t0.__rn <= 2 OFFSET 0
  ) v2 ON true
) s3
-- args: [2]
