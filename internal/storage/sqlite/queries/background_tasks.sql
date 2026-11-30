-- name: FindTaskLaunch :one
SELECT id FROM background_tasks
WHERE chat_id = ? AND user_id = ? AND thread_id = ? AND message_id = ?;

-- name: InsertTask :one
INSERT INTO background_tasks (chat_id, user_id, thread_id, message_id, description)
VALUES (?, ?, ?, ?, ?)
RETURNING id;

-- name: GetTask :one
SELECT * FROM background_tasks
WHERE chat_id = ? AND user_id = ? AND thread_id = ? AND id = ?;

-- name: ListTasks :many
SELECT * FROM background_tasks
WHERE chat_id = ? AND user_id = ? AND thread_id = ?
ORDER BY id DESC
LIMIT sqlc.arg(task_limit);

-- name: ClaimTask :execrows
UPDATE background_tasks
SET status = 'running', step = sqlc.arg(step)
WHERE id = sqlc.arg(id) AND status = 'queued';

-- name: SetTaskStep :execrows
UPDATE background_tasks
SET step = sqlc.arg(step)
WHERE id = sqlc.arg(id) AND status = 'running' AND cancel_requested = 0;

-- name: RequestTaskCancel :one
UPDATE background_tasks
SET status = CASE status WHEN 'queued' THEN 'canceled' ELSE status END,
    notification = CASE status WHEN 'queued' THEN 'pending' ELSE notification END,
    cancel_requested = CASE status WHEN 'running' THEN 1 ELSE 0 END
WHERE chat_id = ? AND user_id = ? AND thread_id = ? AND id = ?
    AND status IN ('queued', 'running')
RETURNING *;

-- name: FinishTask :execrows
UPDATE background_tasks
SET status = CASE cancel_requested WHEN 1 THEN 'canceled' ELSE sqlc.arg(status) END,
    diagnostic = CASE cancel_requested WHEN 1 THEN '' ELSE sqlc.arg(diagnostic) END,
    exit_code = CASE cancel_requested WHEN 1 THEN 0 ELSE sqlc.arg(exit_code) END,
    result_url = CASE cancel_requested WHEN 1 THEN '' ELSE sqlc.arg(result_url) END,
    cancel_requested = 0,
    notification = 'pending'
WHERE id = sqlc.arg(id) AND status = 'running';

-- name: InterruptTask :exec
UPDATE background_tasks
SET status = 'interrupted', cancel_requested = 0, notification = 'pending'
WHERE id = ? AND status IN ('queued', 'running');

-- name: RecoverTasks :exec
UPDATE background_tasks
SET status = 'interrupted', cancel_requested = 0, notification = 'pending'
WHERE chat_id = ? AND user_id = ? AND status IN ('queued', 'running');

-- name: NextTaskNotification :one
SELECT * FROM background_tasks
WHERE chat_id = ? AND user_id = ? AND notification = 'pending'
ORDER BY id
LIMIT 1;

-- name: AttemptTaskNotification :execrows
UPDATE background_tasks
SET notification = 'attempting'
WHERE chat_id = ? AND user_id = ? AND id = ? AND notification = 'pending';

-- name: ConfirmTaskNotification :execrows
UPDATE background_tasks
SET notification = 'sent'
WHERE chat_id = ? AND user_id = ? AND id = ? AND notification = 'attempting';
