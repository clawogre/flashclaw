-- name: ClearIncognito :exec
DELETE FROM incognito_sessions WHERE conversation_id = sqlc.arg(conversation_id);

-- name: StartIncognito :exec
INSERT INTO incognito_sessions (conversation_id, token, choices)
VALUES (sqlc.arg(conversation_id), sqlc.arg(token), sqlc.arg(choices));

-- name: GetIncognito :one
SELECT token, revision, choices, prompt FROM incognito_sessions
WHERE conversation_id = sqlc.arg(conversation_id);

-- name: UpdateIncognito :execrows
UPDATE incognito_sessions SET revision = revision + 1, choices = sqlc.arg(choices), prompt = sqlc.narg(prompt)
WHERE conversation_id = sqlc.arg(conversation_id) AND token = sqlc.arg(token)
  AND revision = sqlc.arg(revision) AND prompt IS NULL;

-- name: IncognitoPrompt :one
SELECT prompt FROM incognito_sessions WHERE conversation_id = sqlc.arg(conversation_id);
