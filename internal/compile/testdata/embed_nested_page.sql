-- request: GET /api/users?select=id,posts(id,title,comments(id,body))&posts.limit=3&posts.comments.limit=2&posts.comments.order=id.desc
SELECT json_build_object('has_next', coalesce(bool_or(s9.__rn > $1), false), 'has_prev', false, 'first', (json_agg(s9.__key ORDER BY s9.__rn ASC) FILTER (WHERE s9.__rn <= $1))->0, 'last', (json_agg(s9.__key ORDER BY s9.__rn ASC) FILTER (WHERE s9.__rn <= $1))->-1, 'n', count(*) FILTER (WHERE s9.__rn <= $1), 'rows', coalesce(json_agg(s9.data ORDER BY s9.__rn ASC) FILTER (WHERE s9.__rn <= $1), '[]'::json)) AS data
FROM (
  SELECT v8.*, t0.__rn
  FROM (
    SELECT t0."id", row_number() OVER (ORDER BY t0."id" ASC) AS __rn
    FROM "public"."users" t0
    ORDER BY t0."id" ASC
    LIMIT 101
  ) t0
  LEFT JOIN LATERAL (
    SELECT json_build_object('id', t0."id", 'posts', l6.data) AS data, jsonb_build_array(t0."id") AS __key
    FROM (SELECT) o7
    LEFT JOIN LATERAL (
      SELECT coalesce(json_agg(s5.data), '[]'::json) AS data
      FROM (
        SELECT json_build_object('id', t1."id", 'title', t1."title", 'comments', l4.data) AS data
        FROM (
          SELECT t1."id", t1."title"
          FROM "public"."posts" t1
          WHERE t1."author_id" = t0."id"
          ORDER BY t1."id" ASC
          LIMIT 3
        ) t1
        LEFT JOIN LATERAL (
          SELECT coalesce(json_agg(s3.data), '[]'::json) AS data
          FROM (
            SELECT json_build_object('id', t2."id", 'body', t2."body") AS data
            FROM "public"."comments" t2
            WHERE t2."post_id" = t1."id"
            ORDER BY t2."id" DESC
            LIMIT 2
          ) s3
        ) l4 ON true
      ) s5
    ) l6 ON true
    WHERE t0.__rn <= 100 OFFSET 0
  ) v8 ON true
) s9
-- args: [100]
