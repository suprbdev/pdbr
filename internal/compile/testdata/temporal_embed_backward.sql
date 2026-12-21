-- request: GET /api/tk_bookings?select=guest,tk_notes(note)
SELECT json_build_object('has_next', coalesce(bool_or(s6.__rn > $1), false), 'has_prev', false, 'first', (json_agg(s6.__key ORDER BY s6.__rn ASC) FILTER (WHERE s6.__rn <= $1))->0, 'last', (json_agg(s6.__key ORDER BY s6.__rn ASC) FILTER (WHERE s6.__rn <= $1))->-1, 'n', count(*) FILTER (WHERE s6.__rn <= $1), 'rows', coalesce(json_agg(s6.data ORDER BY s6.__rn ASC) FILTER (WHERE s6.__rn <= $1), '[]'::json)) AS data
FROM (
  SELECT v5.*, t0.__rn
  FROM (
    SELECT t0."room_id", t0."valid_at", t0."guest", row_number() OVER (ORDER BY t0."room_id" ASC, t0."valid_at" ASC) AS __rn
    FROM "public"."tk_bookings" t0
    ORDER BY t0."room_id" ASC, t0."valid_at" ASC
    LIMIT 101
  ) t0
  LEFT JOIN LATERAL (
    SELECT json_build_object('guest', t0."guest", 'tk_notes', l3.data) AS data, jsonb_build_array(t0."room_id", t0."valid_at") AS __key
    FROM (SELECT) o4
    LEFT JOIN LATERAL (
      SELECT coalesce(json_agg(s2.data), '[]'::json) AS data
      FROM (
        SELECT json_build_object('note', t1."note") AS data
        FROM "public"."tk_notes" t1
        WHERE t1."room_id" = t0."room_id" AND t1."valid_at" && t0."valid_at"
        ORDER BY t1."id" ASC
        LIMIT 100
      ) s2
    ) l3 ON true
    WHERE t0.__rn <= 100 OFFSET 0
  ) v5 ON true
) s6
-- args: [100]
