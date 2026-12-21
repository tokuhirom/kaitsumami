CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE podcasts (
  id                INTEGER PRIMARY KEY,
  feed_url          TEXT    NOT NULL UNIQUE,
  title             TEXT    NOT NULL DEFAULT '',
  site_url          TEXT    NOT NULL DEFAULT '',
  image_url         TEXT    NOT NULL DEFAULT '',
  description       TEXT    NOT NULL DEFAULT '',
  -- language detected from the feed, and the user's override ('' = none)
  language          TEXT    NOT NULL DEFAULT '',
  language_override TEXT    NOT NULL DEFAULT '',
  -- 0 = unsubscribed. The row and its transcripts stay, since they cost money.
  active            INTEGER NOT NULL DEFAULT 1,
  etag              TEXT    NOT NULL DEFAULT '',
  last_modified     TEXT    NOT NULL DEFAULT '',
  next_fetch_at     INTEGER NOT NULL DEFAULT 0,
  last_fetched_at   INTEGER,
  last_error        TEXT    NOT NULL DEFAULT '',
  created_at        INTEGER NOT NULL
);

CREATE TABLE episodes (
  id              INTEGER PRIMARY KEY,
  podcast_id      INTEGER NOT NULL REFERENCES podcasts(id) ON DELETE CASCADE,
  guid            TEXT    NOT NULL,
  title           TEXT    NOT NULL,
  link            TEXT    NOT NULL DEFAULT '',
  audio_url       TEXT    NOT NULL,
  notes           TEXT    NOT NULL DEFAULT '', -- show notes as plain text
  published_at    INTEGER,
  duration_sec    INTEGER NOT NULL DEFAULT 0,  -- 0 = unknown
  -- queued / running / done / failed / skipped
  status          TEXT    NOT NULL,
  stage           TEXT    NOT NULL DEFAULT '', -- what a running episode is doing
  message         TEXT    NOT NULL DEFAULT '', -- why it failed, was skipped or is waiting
  forced          INTEGER NOT NULL DEFAULT 0,  -- asked for by hand: ignores the length limit
  attempts        INTEGER NOT NULL DEFAULT 0,  -- consecutive failures
  next_attempt_at INTEGER NOT NULL DEFAULT 0,
  -- chunk length used for this episode's transcript_parts, fixed at the first split
  chunk_sec       INTEGER NOT NULL DEFAULT 0,
  transcribed_at  INTEGER,
  summary         TEXT    NOT NULL DEFAULT '',
  completed_at    INTEGER,
  created_at      INTEGER NOT NULL,
  UNIQUE (podcast_id, guid)
);
CREATE INDEX episodes_queue     ON episodes(status, next_attempt_at);
CREATE INDEX episodes_completed ON episodes(completed_at);

-- One row per transcription request, written as soon as it returns, so a
-- restart or a failure never pays for the same audio twice.
CREATE TABLE transcript_parts (
  episode_id   INTEGER NOT NULL REFERENCES episodes(id) ON DELETE CASCADE,
  idx          INTEGER NOT NULL,
  start_sec    REAL    NOT NULL,
  duration_sec REAL    NOT NULL,
  text         TEXT    NOT NULL,
  segments     TEXT, -- JSON [{start,end,text}] when the provider returns timestamps
  PRIMARY KEY (episode_id, idx)
);

-- One row per API call that was, or may have been, billed. The unit prices
-- are copied into the row, so a later price change doesn't rewrite history.
CREATE TABLE api_calls (
  id              INTEGER PRIMARY KEY,
  episode_id      INTEGER REFERENCES episodes(id) ON DELETE SET NULL,
  kind            TEXT    NOT NULL, -- transcribe / chat
  provider        TEXT    NOT NULL, -- API host
  model           TEXT    NOT NULL,
  -- 0 = the call failed without an answer (e.g. a timeout) but may be billed
  ok              INTEGER NOT NULL,
  audio_sec       REAL    NOT NULL DEFAULT 0,
  input_tokens    INTEGER NOT NULL DEFAULT 0,
  output_tokens   INTEGER NOT NULL DEFAULT 0,
  yen_per_minute  REAL    NOT NULL DEFAULT 0,
  yen_per_10k_in  REAL    NOT NULL DEFAULT 0,
  yen_per_10k_out REAL    NOT NULL DEFAULT 0,
  yen             REAL    NOT NULL, -- estimate, free quota not deducted
  month           TEXT    NOT NULL, -- YYYY-MM in JST
  created_at      INTEGER NOT NULL
);
CREATE INDEX api_calls_episode ON api_calls(episode_id);
CREATE INDEX api_calls_month   ON api_calls(month);
