-- request: POST /api/rpc/authenticate
SELECT to_jsonb(__fn.v) AS data
FROM (SELECT "public"."authenticate"("user_email" => $1::"text") AS v OFFSET 0) AS __fn
-- args: ["ada@example.com"]
