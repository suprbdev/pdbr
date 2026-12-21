-- request: GET /api/kb/articles?select=id,~search_headline(document=title),m:~raw_headline(highlight_all=true),docs(id,title,~search_headline(document=body))&search=fts(simple).fat%26cat&raw=plfts.rat&docs.search=phfts(english).fat%20cat&limit=3
SELECT json_build_object('has_next', coalesce(bool_or(s5.__rn > $18), false), 'has_prev', false, 'first', (json_agg(s5.__key ORDER BY s5.__rn ASC) FILTER (WHERE s5.__rn <= $18))->0, 'last', (json_agg(s5.__key ORDER BY s5.__rn ASC) FILTER (WHERE s5.__rn <= $18))->-1, 'n', count(*) FILTER (WHERE s5.__rn <= $18), 'rows', coalesce(json_agg(s5.data ORDER BY s5.__rn ASC) FILTER (WHERE s5.__rn <= $18), '[]'::json)) AS data
FROM (
  SELECT v4.*, t0.__rn
  FROM (
    SELECT t0."id", t0."title", t0."raw", t0."author_id", row_number() OVER (ORDER BY t0."id" ASC) AS __rn
    FROM "kb"."articles" t0
    WHERE to_tsvector(t0."raw") @@ plainto_tsquery($15::text) AND (t0."search") @@ to_tsquery($17::regconfig, $16::text)
    ORDER BY t0."id" ASC
    LIMIT 4
  ) t0
  LEFT JOIN LATERAL (
    SELECT json_build_object('id', t0."id", '~search_headline', ts_headline($2::regconfig, left(t0."title", $3::int4), to_tsquery($2::regconfig, $1::text), $4::text), $8::text, ts_headline(CASE WHEN length((t0."raw")::text) <= $6::int4 THEN t0."raw" END, plainto_tsquery($5::text), $7::text), 'docs', l2.data) AS data, jsonb_build_array(t0."id") AS __key
    FROM (SELECT) o3
    LEFT JOIN LATERAL (
      SELECT json_build_object('id', t1."id", 'title', t1."title", '~search_headline', ts_headline($10::regconfig, left(t1."body", $11::int4), phraseto_tsquery($10::regconfig, $9::text), $12::text)) AS data
      FROM "kb"."docs" t1
      WHERE t1."id" = t0."author_id" AND (t1."search") @@ phraseto_tsquery($14::regconfig, $13::text)
      LIMIT 1
    ) l2 ON true
    WHERE t0.__rn <= 3 OFFSET 0
  ) v4 ON true
) s5
-- args: ["fat\u0026cat","simple",65536,"","rat",65536,"HighlightAll=true","m","fat cat","english",65536,"","fat cat","english","rat","fat\u0026cat","simple",3]
