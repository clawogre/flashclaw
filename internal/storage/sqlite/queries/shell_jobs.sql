-- name: ShellGeneration :one
SELECT CAST(COALESCE((SELECT shell_generation FROM conversation_contexts
    WHERE chat_id = sqlc.arg(chat_id) AND thread_id = sqlc.arg(thread_id)), 0) AS INTEGER) AS generation;

-- name: CreateShellJob :execrows
INSERT INTO shell_jobs (id, chat_id, thread_id, generation, name)
SELECT sqlc.arg(id), sqlc.arg(chat_id), sqlc.arg(thread_id), sqlc.arg(generation), sqlc.arg(name)
WHERE sqlc.arg(generation) = CAST(COALESCE((SELECT shell_generation FROM conversation_contexts
    WHERE chat_id = sqlc.arg(chat_id) AND thread_id = sqlc.arg(thread_id)), 0) AS INTEGER);

-- name: ReadShellJob :one
SELECT state, exit_code, stdout, stderr, truncated, name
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

-- name: RecordShellExit :one
UPDATE shell_jobs SET state = 'exited', exit_code = sqlc.narg(exit_code),
    stdout = sqlc.arg(stdout), stderr = sqlc.arg(stderr), truncated = sqlc.arg(truncated),
    completion_pending = (shell_jobs.generation = CAST(COALESCE((SELECT c.shell_generation FROM conversation_contexts AS c
        WHERE c.chat_id = sqlc.arg(chat_id) AND c.thread_id = sqlc.arg(thread_id)), 0) AS INTEGER))
WHERE shell_jobs.id = sqlc.arg(id) AND shell_jobs.chat_id = sqlc.arg(chat_id) AND shell_jobs.thread_id = sqlc.arg(thread_id)
  AND shell_jobs.generation = sqlc.arg(generation) AND shell_jobs.state = 'running'
RETURNING completion_pending;

-- name: PendingShellCompletionTopics :many
SELECT DISTINCT job.thread_id FROM shell_jobs AS job
WHERE job.chat_id = sqlc.arg(chat_id) AND job.completion_pending = 1
  AND job.generation = CAST(COALESCE((SELECT c.shell_generation FROM conversation_contexts AS c
      WHERE c.chat_id = job.chat_id AND c.thread_id = job.thread_id), 0) AS INTEGER)
ORDER BY job.thread_id LIMIT sqlc.arg(topic_limit);

-- name: TakeShellCompletions :many
UPDATE shell_jobs SET completion_pending = 0
WHERE id IN (
    SELECT job.id FROM shell_jobs AS job
    WHERE job.chat_id = sqlc.arg(chat_id) AND job.thread_id = sqlc.arg(thread_id)
      AND job.generation = sqlc.arg(generation) AND job.completion_pending = 1
      AND job.generation = CAST(COALESCE((SELECT c.shell_generation FROM conversation_contexts AS c
          WHERE c.chat_id = sqlc.arg(chat_id) AND c.thread_id = sqlc.arg(thread_id)), 0) AS INTEGER)
    ORDER BY job.id LIMIT sqlc.arg(event_limit)
)
RETURNING id, exit_code, name;

-- name: ClearShellCompletions :exec
UPDATE shell_jobs SET completion_pending = 0 WHERE chat_id = ? AND thread_id = ? AND completion_pending = 1;

-- name: InterruptShellJobsForKey :exec
UPDATE shell_jobs SET state = 'interrupted_by_restart'
WHERE chat_id = sqlc.arg(chat_id) AND thread_id = sqlc.arg(thread_id) AND state = 'running';

-- name: HasPendingShellCompletionsForKey :one
SELECT EXISTS (
    SELECT 1 FROM shell_jobs AS job
    WHERE job.chat_id = sqlc.arg(chat_id) AND job.thread_id = sqlc.arg(thread_id)
      AND job.completion_pending = 1
      AND job.generation = CAST(COALESCE((SELECT c.shell_generation FROM conversation_contexts AS c
          WHERE c.chat_id = job.chat_id AND c.thread_id = job.thread_id), 0) AS INTEGER)
) AS pending;
