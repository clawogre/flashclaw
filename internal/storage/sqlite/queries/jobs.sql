-- name: StartJob :execrows
INSERT INTO shell_jobs (job_id,conversation_id,generation,name,state,origin_turn_id)
SELECT CAST(sqlc.arg(job_id) AS TEXT),c.id,c.generation,CAST(sqlc.arg(name) AS TEXT),'running',CAST(sqlc.arg(origin_turn_id) AS INTEGER)
FROM conversations c WHERE c.id=sqlc.arg(conversation_id) AND c.generation=sqlc.arg(generation)
  AND (sqlc.arg(origin_turn_id)=0 OR EXISTS (
    SELECT 1 FROM turns t WHERE t.id=sqlc.arg(origin_turn_id) AND t.conversation_id=c.id AND t.state='running'
  ));

-- name: GetClaimedShellOrigin :one
SELECT j.origin_turn_id
FROM shell_jobs j JOIN conversations c ON c.id=j.conversation_id AND c.generation=j.generation
WHERE j.conversation_id=sqlc.arg(conversation_id) AND j.generation=sqlc.arg(generation)
  AND j.job_id=sqlc.arg(job_id) AND j.state='exited' AND j.completion_pending=0;

-- name: GetJob :one
SELECT j.job_id,j.name,j.state,j.exit_code,j.stdout,j.stderr,j.truncated
FROM shell_jobs j JOIN conversations c ON c.id=j.conversation_id AND c.generation=j.generation
WHERE j.conversation_id=sqlc.arg(conversation_id) AND j.job_id=sqlc.arg(job_id)
  AND (j.generation=sqlc.narg(generation) OR sqlc.narg(generation) IS NULL);

-- name: FinishJob :execrows
UPDATE shell_jobs SET state=sqlc.arg(state), exit_code=sqlc.narg(exit_code),
    stdout=CAST(CAST(sqlc.arg(stdout) AS TEXT) AS BLOB), stderr=CAST(CAST(sqlc.arg(stderr) AS TEXT) AS BLOB),
    truncated=sqlc.arg(truncated), completion_pending=sqlc.arg(completion_pending)
WHERE job_id=sqlc.arg(job_id) AND conversation_id=sqlc.arg(conversation_id)
  AND shell_jobs.generation=sqlc.arg(generation) AND state='running'
  AND EXISTS(SELECT 1 FROM conversations c WHERE c.id=sqlc.arg(conversation_id) AND c.generation=sqlc.arg(generation));

-- name: SaveRunningJobOutput :exec
UPDATE shell_jobs SET stdout=CAST(CAST(sqlc.arg(stdout) AS TEXT) AS BLOB),stderr=CAST(CAST(sqlc.arg(stderr) AS TEXT) AS BLOB),truncated=sqlc.arg(truncated)
WHERE conversation_id=sqlc.arg(conversation_id) AND generation=sqlc.arg(generation)
  AND job_id=sqlc.arg(job_id) AND state='running';

-- name: ListShellEvents :many
SELECT j.job_id,j.name,j.state,j.exit_code
FROM shell_jobs j JOIN conversations c ON c.id=j.conversation_id AND c.generation=j.generation
WHERE j.conversation_id=sqlc.arg(conversation_id) AND c.generation=sqlc.arg(generation) AND j.completion_pending=1
ORDER BY j.job_id LIMIT sqlc.arg(page_size);

-- name: ClaimShellEvent :execrows
UPDATE shell_jobs SET completion_pending=0
WHERE conversation_id=sqlc.arg(conversation_id) AND generation=sqlc.arg(generation)
  AND job_id=sqlc.arg(job_id) AND completion_pending=1;

-- name: HasJobExits :one
SELECT CAST(EXISTS(
    SELECT 1 FROM shell_jobs j JOIN conversations c ON c.id=j.conversation_id AND c.generation=j.generation
    WHERE j.conversation_id=sqlc.arg(conversation_id) AND j.completion_pending=1
) AS INTEGER);

-- name: ResetJobs :many
UPDATE shell_jobs SET state=CASE WHEN state='running' THEN 'interrupted_by_reset' ELSE state END, completion_pending=0
WHERE conversation_id=sqlc.arg(conversation_id) AND (state='running' OR completion_pending=1)
RETURNING state;

-- name: InterruptRunningJobs :exec
UPDATE shell_jobs SET state='interrupted_by_restart' WHERE conversation_id=sqlc.arg(conversation_id) AND state='running';
