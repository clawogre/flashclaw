-- +goose Up
-- Image normalization and captured shell output limits are enforced in Go.
-- Rebuild inbound_media in the same transaction to keep its image FK valid.
CREATE TABLE images_new (
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    image_id TEXT NOT NULL CHECK (image_id <> ''),
    digest TEXT NOT NULL CHECK (length(digest) = 64 AND digest NOT GLOB '*[^0-9a-f]*'),
    format TEXT NOT NULL CHECK (format IN ('jpg','png','webp','gif')),
    size_bytes INTEGER NOT NULL CHECK (size_bytes > 0),
    width INTEGER NOT NULL CHECK (width > 0),
    height INTEGER NOT NULL CHECK (height > 0),
    original_digest TEXT CHECK (length(original_digest) = 64 AND original_digest NOT GLOB '*[^0-9a-f]*'),
    original_format TEXT CHECK (original_format IN ('jpg','png','webp','gif')),
    original_size_bytes INTEGER CHECK (original_size_bytes > 0),
    original_width INTEGER CHECK (original_width > 0),
    original_height INTEGER CHECK (original_height > 0),
    PRIMARY KEY (conversation_id,image_id),
    CHECK ((original_digest IS NULL) = (original_format IS NULL)
           AND (original_digest IS NULL) = (original_size_bytes IS NULL)
           AND (original_digest IS NULL) = (original_width IS NULL)
           AND (original_digest IS NULL) = (original_height IS NULL))
) STRICT, WITHOUT ROWID;
INSERT INTO images_new (conversation_id,image_id,digest,format,size_bytes,width,height,original_digest,original_format,original_size_bytes,original_width,original_height)
SELECT conversation_id,image_id,digest,format,size_bytes,width,height,original_digest,original_format,original_size_bytes,original_width,original_height FROM images;

CREATE TABLE inbound_media_new (
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    external_message_key TEXT NOT NULL CHECK (external_message_key <> ''),
    part_no INTEGER NOT NULL CHECK (part_no >= 0),
    bundle_key TEXT NOT NULL CHECK (bundle_key <> ''),
    bundle_order INTEGER NOT NULL CHECK (bundle_order >= 0),
    media_kind TEXT NOT NULL CHECK (media_kind IN ('image','document','video','video_note','voice')),
    image_id TEXT,
    file_ref TEXT CHECK (file_ref <> ''),
    caption TEXT,
    PRIMARY KEY (conversation_id,external_message_key,part_no),
    UNIQUE (conversation_id,bundle_key,bundle_order),
    FOREIGN KEY (conversation_id,image_id) REFERENCES images_new(conversation_id,image_id),
    CHECK ((media_kind = 'image') = (image_id IS NOT NULL)),
    CHECK ((media_kind <> 'image') = (file_ref IS NOT NULL))
) STRICT, WITHOUT ROWID;
INSERT INTO inbound_media_new (conversation_id,external_message_key,part_no,bundle_key,bundle_order,media_kind,image_id,file_ref,caption)
SELECT conversation_id,external_message_key,part_no,bundle_key,bundle_order,media_kind,image_id,file_ref,caption FROM inbound_media;
DROP TABLE inbound_media;
DROP TABLE images;
ALTER TABLE images_new RENAME TO images;
ALTER TABLE inbound_media_new RENAME TO inbound_media;
CREATE INDEX inbound_media_file_ref ON inbound_media (file_ref) WHERE file_ref IS NOT NULL;

CREATE TABLE shell_jobs_new (
    job_id TEXT PRIMARY KEY CHECK (job_id <> ''),
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    generation INTEGER NOT NULL CHECK (generation >= 0),
    name TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('running','exited','failed_to_start','failed_to_wait',
                                        'interrupted_by_restart','interrupted_by_reset')),
    exit_code INTEGER,
    stdout BLOB NOT NULL DEFAULT X'',
    stderr BLOB NOT NULL DEFAULT X'',
    truncated INTEGER NOT NULL DEFAULT 0 CHECK (truncated IN (0,1)),
    completion_pending INTEGER NOT NULL DEFAULT 0 CHECK (completion_pending IN (0,1)),
    origin_turn_id INTEGER NOT NULL DEFAULT 0 CHECK (origin_turn_id >= 0),
    CHECK ((state = 'exited') = (exit_code IS NOT NULL)),
    CHECK (state = 'exited' OR completion_pending = 0)
) STRICT;
INSERT INTO shell_jobs_new (job_id,conversation_id,generation,name,state,exit_code,stdout,stderr,truncated,completion_pending,origin_turn_id)
SELECT job_id,conversation_id,generation,name,state,exit_code,stdout,stderr,truncated,completion_pending,origin_turn_id FROM shell_jobs;
DROP TABLE shell_jobs;
ALTER TABLE shell_jobs_new RENAME TO shell_jobs;
CREATE INDEX shell_jobs_pending ON shell_jobs(conversation_id,generation,job_id) WHERE completion_pending = 1;
CREATE INDEX shell_jobs_running ON shell_jobs(conversation_id,generation,job_id) WHERE state = 'running';

-- +goose Down
-- Restoring old limits rejects incompatible rows instead of truncating or dropping data.
CREATE TABLE images_new (
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    image_id TEXT NOT NULL CHECK (image_id <> ''),
    digest TEXT NOT NULL CHECK (length(digest) = 64 AND digest NOT GLOB '*[^0-9a-f]*'),
    format TEXT NOT NULL CHECK (format IN ('jpg','png','webp','gif')),
    size_bytes INTEGER NOT NULL CHECK (size_bytes BETWEEN 1 AND 5000000),
    width INTEGER NOT NULL CHECK (width BETWEEN 1 AND 8192),
    height INTEGER NOT NULL CHECK (height BETWEEN 1 AND 8192 AND width * height <= 16000000),
    original_digest TEXT CHECK (length(original_digest) = 64 AND original_digest NOT GLOB '*[^0-9a-f]*'),
    original_format TEXT CHECK (original_format IN ('jpg','png','webp','gif')),
    original_size_bytes INTEGER CHECK (original_size_bytes > 0),
    original_width INTEGER CHECK (original_width > 0),
    original_height INTEGER CHECK (original_height > 0),
    PRIMARY KEY (conversation_id,image_id),
    CHECK ((original_digest IS NULL) = (original_format IS NULL)
           AND (original_digest IS NULL) = (original_size_bytes IS NULL)
           AND (original_digest IS NULL) = (original_width IS NULL)
           AND (original_digest IS NULL) = (original_height IS NULL))
) STRICT, WITHOUT ROWID;
INSERT INTO images_new (conversation_id,image_id,digest,format,size_bytes,width,height,original_digest,original_format,original_size_bytes,original_width,original_height)
SELECT conversation_id,image_id,digest,format,size_bytes,width,height,original_digest,original_format,original_size_bytes,original_width,original_height FROM images;

CREATE TABLE inbound_media_new (
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    external_message_key TEXT NOT NULL CHECK (external_message_key <> ''),
    part_no INTEGER NOT NULL CHECK (part_no >= 0),
    bundle_key TEXT NOT NULL CHECK (bundle_key <> ''),
    bundle_order INTEGER NOT NULL CHECK (bundle_order >= 0),
    media_kind TEXT NOT NULL CHECK (media_kind IN ('image','document','video','video_note','voice')),
    image_id TEXT,
    file_ref TEXT CHECK (file_ref <> ''),
    caption TEXT,
    PRIMARY KEY (conversation_id,external_message_key,part_no),
    UNIQUE (conversation_id,bundle_key,bundle_order),
    FOREIGN KEY (conversation_id,image_id) REFERENCES images_new(conversation_id,image_id),
    CHECK ((media_kind = 'image') = (image_id IS NOT NULL)),
    CHECK ((media_kind <> 'image') = (file_ref IS NOT NULL))
) STRICT, WITHOUT ROWID;
INSERT INTO inbound_media_new (conversation_id,external_message_key,part_no,bundle_key,bundle_order,media_kind,image_id,file_ref,caption)
SELECT conversation_id,external_message_key,part_no,bundle_key,bundle_order,media_kind,image_id,file_ref,caption FROM inbound_media;
DROP TABLE inbound_media;
DROP TABLE images;
ALTER TABLE images_new RENAME TO images;
ALTER TABLE inbound_media_new RENAME TO inbound_media;
CREATE INDEX inbound_media_file_ref ON inbound_media (file_ref) WHERE file_ref IS NOT NULL;

CREATE TABLE shell_jobs_new (
    job_id TEXT PRIMARY KEY CHECK (job_id <> ''),
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    generation INTEGER NOT NULL CHECK (generation >= 0),
    name TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('running','exited','failed_to_start','failed_to_wait',
                                        'interrupted_by_restart','interrupted_by_reset')),
    exit_code INTEGER,
    stdout BLOB NOT NULL DEFAULT X'' CHECK (length(stdout) <= 16384),
    stderr BLOB NOT NULL DEFAULT X'' CHECK (length(stderr) <= 16384),
    truncated INTEGER NOT NULL DEFAULT 0 CHECK (truncated IN (0,1)),
    completion_pending INTEGER NOT NULL DEFAULT 0 CHECK (completion_pending IN (0,1)),
    origin_turn_id INTEGER NOT NULL DEFAULT 0 CHECK (origin_turn_id >= 0),
    CHECK ((state = 'exited') = (exit_code IS NOT NULL)),
    CHECK (state = 'exited' OR completion_pending = 0)
) STRICT;
INSERT INTO shell_jobs_new (job_id,conversation_id,generation,name,state,exit_code,stdout,stderr,truncated,completion_pending,origin_turn_id)
SELECT job_id,conversation_id,generation,name,state,exit_code,stdout,stderr,truncated,completion_pending,origin_turn_id FROM shell_jobs;
DROP TABLE shell_jobs;
ALTER TABLE shell_jobs_new RENAME TO shell_jobs;
CREATE INDEX shell_jobs_pending ON shell_jobs(conversation_id,generation,job_id) WHERE completion_pending = 1;
CREATE INDEX shell_jobs_running ON shell_jobs(conversation_id,generation,job_id) WHERE state = 'running';
