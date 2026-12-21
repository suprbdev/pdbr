-- request: GET /api/posts?select=id::text,excerpt(max_chars=5),...users(email,theme:settings->>theme,n:post_count)&title=imatch(any).{^n,^c}&order=id
SELECT json_build_object('has_next', coalesce(bool_or(s5.__rn > $6), false), 'has_prev', false, 'first', (json_agg(s5.__key ORDER BY s5.__rn ASC) FILTER (WHERE s5.__rn <= $6))->0, 'last', (json_agg(s5.__key ORDER BY s5.__rn ASC) FILTER (WHERE s5.__rn <= $6))->-1, 'n', count(*) FILTER (WHERE s5.__rn <= $6), 'rows', coalesce(json_agg(s5.data ORDER BY s5.__rn ASC) FILTER (WHERE s5.__rn <= $6), '[]'::json)) AS data
FROM (
  SELECT v4.*, t0.__rn
  FROM (
    SELECT t0."id", t0."author_id", t0."title", t0."body", t0."published", row_number() OVER (ORDER BY t0."id" ASC) AS __rn
    FROM "public"."posts" t0
    WHERE t0."title" ~* ANY($5::"text"[])
    ORDER BY t0."id" ASC
    LIMIT 101
  ) t0
  LEFT JOIN LATERAL (
    SELECT json_build_object('id', to_json((t0."id")::"pg_catalog"."text"), 'excerpt', "public"."posts_excerpt"("p" => ROW(t0."id", t0."author_id", t0."title", t0."body", t0."published")::"public"."posts", "max_chars" => $1::"int4"), 'email', l1.v0, $3::text, l1.v1, $4::text, l1.v2) AS data, jsonb_build_array(t0."id") AS __key
    FROM (SELECT) o3
    LEFT JOIN LATERAL (
      SELECT t2."email" AS v0, (t2."settings" ->> $2::text) AS v1, ("public"."users_post_count"("u" => ROW(t2."id", t2."email", t2."full_name", t2."mood", t2."settings", t2."tags", t2."balance", t2."created_at", t2."address", t2."prev_addresses", t2."moods")::"public"."users"))::text AS v2
      FROM "public"."users" t2
      WHERE t2."id" = t0."author_id"
      LIMIT 1
    ) l1 ON true
    WHERE t0.__rn <= 100 OFFSET 0
  ) v4 ON true
) s5
-- args: [5,"theme","theme","n",["^n","^c"],100]
