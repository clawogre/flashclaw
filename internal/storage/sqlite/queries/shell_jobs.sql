-- name: ShellGeneration :one
SELECT CAST(COALESCE((SELECT shell_generation FROM conversation_contexts
    WHERE chat_id = sqlc.arg(chat_id) AND thread_id = sqlc.arg(thread_id)), 0) AS INTEGER) AS generation;

-- name: CreateShellJob :execrows
INSERT INTO shell_jobs (id, chat_id, thread_id, generation)
SELECT sqlc.arg(id), sqlc.arg(chat_id), sqlc.arg(thread_id), sqlc.arg(generation)
WHERE sqlc.arg(generation) = CAST(COALESCE((SELECT shell_generation FROM conversation_contexts
    WHERE chat_id = sqlc.arg(chat_id) AND thread_id = sqlc.arg(thread_id)), 0) AS INTEGER);

-- name: ReadShellJob :one
SELECT state, exit_code, stdout, stderr, truncated
FROM shell_jobs AS job
WHERE job.id = sqlc.arg(id) AND job.chat_id = sqlc.arg(chat_id) AND job.thread_id = sqlc.arg(thread_id)
  AND job.generation = sqlc.arg(generation)
  AND job.generation = CAST(COALESCE((SELECT c.shell_generation FROM conversation_contexts AS c
      WHERE c.chat_id = sqlc.arg(chat_id) AND c.thread_id = sqlc.arg(thread_id)), 0) AS INTEGER);

-- name: SaveShellJob :execrows
UPDATE shell_jobs SET state = sqlc.arg(state), exit_code = sqlc.narg(exit_code),
    stdout = sqlc.arg(stdout), stderr = sqlc.arg(stderr), truncated = sqlc.arg(truncated)
WHERE id = sqlc.arg(id) AND chat_id = sqlc.arg(chat_id) AND thread_id = sqlc.arg(thread_id)
  AND generation = sqlc.arg(generation) AND state = 'running';

-- name: InterruptShellJobs :exec
UPDATE shell_jobs SET state = 'interrupted_by_restart' WHERE chat_id = ? AND state = 'running';
