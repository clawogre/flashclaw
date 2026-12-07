-- name: RegisterImage :execrows
INSERT INTO images (conversation_id,image_id,digest,format,size_bytes,width,height)
VALUES (sqlc.arg(conversation_id),sqlc.arg(image_id),sqlc.arg(digest),sqlc.arg(format),sqlc.arg(size_bytes),sqlc.arg(width),sqlc.arg(height))
ON CONFLICT(conversation_id,image_id) DO UPDATE SET digest=excluded.digest
WHERE images.digest=excluded.digest AND images.format=excluded.format AND images.size_bytes=excluded.size_bytes
  AND images.width=excluded.width AND images.height=excluded.height;

-- name: GetImage :one
SELECT digest,format,size_bytes,width,height FROM images
WHERE conversation_id=sqlc.arg(conversation_id) AND image_id=sqlc.arg(image_id);

-- name: HasImage :one
SELECT CAST(EXISTS(SELECT 1 FROM images WHERE conversation_id=sqlc.arg(conversation_id) AND image_id=sqlc.arg(image_id)) AS INTEGER);

-- name: HasConversationImages :one
SELECT CAST(EXISTS(SELECT 1 FROM images WHERE conversation_id=sqlc.arg(conversation_id)) AS INTEGER);

-- name: HasMediaBundle :one
SELECT CAST(EXISTS(SELECT 1 FROM inbound_media
    WHERE conversation_id=sqlc.arg(conversation_id) AND bundle_key=sqlc.arg(bundle_key)) AS INTEGER);

-- name: FindMessageBundle :one
SELECT bundle_key FROM inbound_media
WHERE conversation_id=sqlc.arg(conversation_id) AND external_message_key=sqlc.arg(external_message_key) LIMIT 1;

-- name: InsertMediaPart :exec
INSERT INTO inbound_media (conversation_id,external_message_key,part_no,bundle_key,bundle_order,media_kind,image_id,file_ref,caption)
VALUES (sqlc.arg(conversation_id),sqlc.arg(external_message_key),sqlc.arg(part_no),sqlc.arg(bundle_key),
    sqlc.arg(bundle_order),sqlc.arg(media_kind),sqlc.narg(image_id),sqlc.narg(file_ref),sqlc.narg(caption));

-- name: GetAttachmentRef :one
SELECT CAST(file_ref AS TEXT) FROM inbound_media
WHERE conversation_id=sqlc.arg(conversation_id) AND external_message_key=sqlc.arg(external_message_key)
  AND part_no=sqlc.arg(part_no) AND file_ref IS NOT NULL;

-- name: ListMediaBundle :many
SELECT bundle_key,external_message_key,part_no,media_kind,image_id,file_ref,caption
FROM inbound_media m WHERE m.conversation_id=sqlc.arg(conversation_id) AND
  ((CAST(sqlc.arg(group_key) AS TEXT)<>'' AND m.bundle_key=sqlc.arg(bundle_key))
  OR (CAST(sqlc.arg(group_key) AS TEXT)='' AND m.bundle_key IN
    (SELECT b.bundle_key FROM inbound_media b WHERE b.conversation_id=sqlc.arg(conversation_id)
      AND b.external_message_key=sqlc.arg(external_message_key))))
ORDER BY bundle_order;

-- name: HasAttachments :one
SELECT CAST(EXISTS(SELECT 1 FROM inbound_media WHERE file_ref IS NOT NULL) AS INTEGER);

-- name: HasSharedInboundRef :one
SELECT CAST(EXISTS(
    SELECT 1 FROM inbound_media WHERE file_ref = CAST(sqlc.arg(tagged_ref) AS TEXT)
    UNION ALL
    SELECT 1 FROM inbound_media m
    JOIN conversations c ON c.id = m.conversation_id
    JOIN channel_chats chat ON chat.id = c.chat_id
    WHERE m.file_ref = CAST(sqlc.arg(plain_ref) AS TEXT) AND chat.channel = 'feishu'
) AS INTEGER);
