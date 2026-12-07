-- +goose Up
-- "FCLW" identifies the new single database, not either retired database.
PRAGMA application_id = 1178815575;

CREATE TABLE channel_chats (
    id INTEGER PRIMARY KEY,
    channel TEXT NOT NULL CHECK (channel IN ('telegram', 'feishu')),
    connector_key TEXT NOT NULL CHECK (connector_key <> ''),
    principal_key TEXT NOT NULL CHECK (principal_key <> ''),
    external_chat_key TEXT NOT NULL CHECK (external_chat_key <> ''),
    chat_kind TEXT NOT NULL CHECK (chat_kind IN ('private', 'group')),
    display_name TEXT,
    UNIQUE (channel, connector_key, principal_key, chat_kind, external_chat_key)
) STRICT;

CREATE TABLE conversations (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id INTEGER NOT NULL REFERENCES channel_chats(id),
    external_thread_key TEXT NOT NULL CHECK (external_thread_key <> ''),
    model_ref TEXT CHECK (model_ref <> ''),
    routing_session_id TEXT CHECK (routing_session_id <> ''),
    generation INTEGER NOT NULL DEFAULT 0 CHECK (generation >= 0),
    UNIQUE (chat_id, external_thread_key)
) STRICT;

CREATE TABLE context_epochs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    base_summary TEXT NOT NULL DEFAULT '',
    base_summary_memory_safe INTEGER NOT NULL DEFAULT 1 CHECK (base_summary_memory_safe IN (0,1)),
    base_through_turn_id INTEGER NOT NULL DEFAULT 0,
    owned_after_turn_id INTEGER NOT NULL DEFAULT 0,
    stable_through_turn_id INTEGER NOT NULL DEFAULT 0,
    memorized_through_turn_id INTEGER NOT NULL DEFAULT 0,
    closed_at INTEGER,
    pending_daily_day TEXT,
    pending_daily_through_turn_id INTEGER,
    CHECK (0 <= base_through_turn_id AND base_through_turn_id <= owned_after_turn_id
           AND owned_after_turn_id <= memorized_through_turn_id
           AND memorized_through_turn_id <= stable_through_turn_id),
    CHECK ((pending_daily_day IS NULL) = (pending_daily_through_turn_id IS NULL)),
    CHECK (pending_daily_through_turn_id > memorized_through_turn_id
           AND pending_daily_through_turn_id <= stable_through_turn_id)
) STRICT;
CREATE UNIQUE INDEX context_epochs_active ON context_epochs(conversation_id) WHERE closed_at IS NULL;
CREATE INDEX context_epochs_pending ON context_epochs(conversation_id,id)
    WHERE stable_through_turn_id > memorized_through_turn_id;

CREATE TABLE turns (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    state TEXT NOT NULL CHECK (state IN ('running','answered','silent','unfinished')),
    final_text TEXT,
    memory_excluded INTEGER NOT NULL CHECK (memory_excluded IN (0,1)),
    started_at INTEGER NOT NULL,
    ended_at INTEGER,
    CHECK ((state = 'running') = (ended_at IS NULL)),
    CHECK ((state = 'answered') = (final_text IS NOT NULL)),
    CHECK (final_text <> '')
) STRICT;
CREATE INDEX turns_conversation ON turns(conversation_id,id);
CREATE UNIQUE INDEX turns_running ON turns(conversation_id) WHERE state = 'running';

CREATE TABLE turn_steps (
    turn_id INTEGER NOT NULL REFERENCES turns(id),
    seq INTEGER NOT NULL CHECK (seq >= 0),
    kind TEXT NOT NULL CHECK (kind IN ('input','tool_round')),
    input_source TEXT CHECK (input_source IN ('user','ticker','shell_completion')),
    body TEXT NOT NULL,
    input_metadata TEXT CHECK (json_valid(input_metadata) AND json_type(input_metadata) = 'object'),
    image_ids TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(image_ids) AND json_type(image_ids) = 'array'),
    PRIMARY KEY (turn_id,seq),
    CHECK (seq > 0 OR kind = 'input'),
    CHECK ((kind = 'input' AND input_source IS NOT NULL)
           OR (kind = 'tool_round' AND input_source IS NULL AND input_metadata IS NULL AND image_ids = '[]'))
) STRICT, WITHOUT ROWID;

CREATE TABLE tool_calls (
    turn_id INTEGER NOT NULL,
    step_seq INTEGER NOT NULL,
    position INTEGER NOT NULL CHECK (position >= 0),
    provider_call_id TEXT NOT NULL,
    tool_name TEXT NOT NULL CHECK (tool_name <> ''),
    arguments TEXT NOT NULL CHECK (json_valid(arguments) AND json_type(arguments) = 'object'),
    result TEXT,
    image_ids TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(image_ids) AND json_type(image_ids) = 'array'),
    PRIMARY KEY (turn_id,step_seq,position),
    FOREIGN KEY (turn_id,step_seq) REFERENCES turn_steps(turn_id,seq),
    CHECK (result IS NOT NULL OR image_ids = '[]')
) STRICT, WITHOUT ROWID;

CREATE TABLE images (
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

CREATE TABLE inbound_media (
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
    FOREIGN KEY (conversation_id,image_id) REFERENCES images(conversation_id,image_id),
    CHECK ((media_kind = 'image') = (image_id IS NOT NULL)),
    CHECK ((media_kind <> 'image') = (file_ref IS NOT NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE session_tickers (
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    name TEXT NOT NULL CHECK (name <> ''),
    description TEXT NOT NULL CHECK (description <> ''),
    interval_ns INTEGER NOT NULL CHECK (interval_ns BETWEEN 180000000000 AND 2592000000000000),
    next_at INTEGER NOT NULL,
    expires_at INTEGER,
    PRIMARY KEY (conversation_id,name)
) STRICT, WITHOUT ROWID;
CREATE INDEX session_tickers_due ON session_tickers(next_at,conversation_id,name);

CREATE TABLE ticker_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    ticker_name TEXT NOT NULL,
    description TEXT NOT NULL,
    scheduled_at INTEGER NOT NULL,
    is_last_trigger INTEGER NOT NULL CHECK (is_last_trigger IN (0,1)),
    announce_attempted INTEGER NOT NULL DEFAULT 0 CHECK (announce_attempted IN (0,1))
) STRICT;
CREATE INDEX ticker_events_pending ON ticker_events(conversation_id,scheduled_at,id);
CREATE INDEX ticker_events_unannounced ON ticker_events(conversation_id,scheduled_at,id) WHERE announce_attempted = 0;

CREATE TABLE shell_jobs (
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
    CHECK ((state = 'exited') = (exit_code IS NOT NULL)),
    CHECK (state = 'exited' OR completion_pending = 0)
) STRICT;
CREATE INDEX shell_jobs_pending ON shell_jobs(conversation_id,generation,job_id) WHERE completion_pending = 1;
CREATE INDEX shell_jobs_running ON shell_jobs(conversation_id,generation,job_id) WHERE state = 'running';

CREATE TABLE memory_rollup_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    first_day TEXT NOT NULL,
    calendar_tz TEXT NOT NULL
) STRICT;

CREATE TABLE memory_rollup_results (
    kind TEXT NOT NULL CHECK (kind IN ('day_to_week','week_to_month')),
    source_day TEXT NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('appended','no_change')),
    PRIMARY KEY (kind,source_day)
) STRICT, WITHOUT ROWID;
