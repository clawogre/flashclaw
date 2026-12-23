-- name: ClearIncognito :exec
DELETE FROM incognito_sessions WHERE conversation_id = sqlc.arg(conversation_id);

-- name: StartIncognito :exec
INSERT INTO incognito_sessions (conversation_id, token, choices, request_id)
VALUES (sqlc.arg(conversation_id), sqlc.arg(token), sqlc.arg(choices), sqlc.arg(request_id));

-- name: GetIncognito :one
SELECT token, revision, choices, prompt, request_id FROM incognito_sessions
WHERE conversation_id = sqlc.arg(conversation_id);

-- name: UpdateIncognito :execrows
UPDATE incognito_sessions SET revision = revision + 1, choices = sqlc.arg(choices), prompt = sqlc.narg(prompt)
WHERE incognito_sessions.conversation_id = sqlc.arg(conversation_id) AND token = sqlc.arg(token)
  AND revision = sqlc.arg(revision) AND prompt IS NULL AND (request_id=0 OR EXISTS (
    SELECT 1 FROM pending_inputs p WHERE p.conversation_id=incognito_sessions.conversation_id
      AND p.id=incognito_sessions.request_id AND p.incognito_reset=1 AND p.payload IS NOT NULL));

-- name: IncognitoPrompt :one
SELECT i.prompt FROM conversations c
LEFT JOIN incognito_sessions i ON i.conversation_id=c.id AND NOT EXISTS (
    SELECT 1 FROM pending_inputs p WHERE p.conversation_id=c.id AND p.incognito_reset=1
      AND p.payload IS NOT NULL AND p.id<>i.request_id)
WHERE c.id=sqlc.arg(conversation_id) AND (i.conversation_id IS NOT NULL OR EXISTS (
    SELECT 1 FROM pending_inputs p WHERE p.conversation_id=c.id AND p.incognito_reset=1 AND p.payload IS NOT NULL));
