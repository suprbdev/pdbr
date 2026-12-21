-- request: GET /api/users?select=id,posts(id,title)&posts.order=title.desc&posts.limit=5&posts.offset=5&posts.title=sw.A
SELECT json_build_object('has_next', coalesce(bool_or(s6.__rn > $3), false), 'has_prev', false, 'first', (json_agg(s6.__key ORDER BY s6.__rn ASC) FILTER (WHERE s6.__rn <= $3))->0, 'last', (json_agg(s6.__key ORDER BY s6.__rn ASC) FILTER (WHERE s6.__rn <= $3))->-1, 'n', count(*) FILTER (WHERE s6.__rn <= $3), 'rows', coalesce(json_agg(s6.data ORDER BY s6.__rn ASC) FILTER (WHERE s6.__rn <= $3), '[]'::json)) AS data
FROM (
  SELECT v5.*, t0.__rn
  FROM (
    SELECT t0."id", row_number() OVER (ORDER BY t0."id" ASC) AS __rn
    FROM "public"."users" t0
    ORDER BY t0."id" ASC
    LIMIT 101
  ) t0
  LEFT JOIN LATERAL (
    SELECT json_build_object('id', t0."id", 'posts', l3.data) AS data, jsonb_build_array(t0."id") AS __key
    FROM (SELECT) o4
    LEFT JOIN LATERAL (
      SELECT coalesce(json_agg(s2.data), '[]'::json) AS data
      FROM (
        SELECT json_build_object('id', t1."id", 'title', t1."title") AS data
        FROM (
          SELECT t1."id", t1."title"
          FROM "public"."posts" t1
          WHERE t1."author_id" = t0."id" AND t1."title" LIKE $1 || '%'
          ORDER BY t1."title" DESC, t1."id" ASC
          LIMIT 5
          OFFSET $2
        ) t1
      ) s2
    ) l3 ON true
    WHERE t0.__rn <= 100 OFFSET 0
  ) v5 ON true
) s6
-- args: ["A",5,100]
