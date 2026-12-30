-- The schema as built by the last release without schema versions (cb35209).
-- Frozen: never edit it to follow the code.
CREATE TABLE IF NOT EXISTS events (
    id            INTEGER PRIMARY KEY,
    slug          TEXT NOT NULL,
    title         TEXT NOT NULL,
    venue         TEXT,
    category      TEXT,
    event_date    TEXT,
    url           TEXT NOT NULL,
    image_url     TEXT,
    discovered_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
    purchased     BOOLEAN NOT NULL DEFAULT 0,
    invite_status TEXT CHECK (invite_status IN ('pending','sent','failed')),
    invite_error  TEXT,
    hidden        BOOLEAN NOT NULL DEFAULT 0,
    hub_slug      TEXT
);

CREATE TABLE IF NOT EXISTS notifications (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id            INTEGER NOT NULL REFERENCES events(id),
    status              TEXT NOT NULL CHECK (status IN ('pending','sent','failed')),
    telegram_message_id TEXT,
    attempted_at        TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
    confirmed_at        TEXT,
    error               TEXT,
    triggered_by        TEXT NOT NULL DEFAULT 'scraper',
    delivery_seq        INTEGER,
    channel             TEXT NOT NULL DEFAULT 'telegram',
    dedup_key           TEXT,
    attempts            INTEGER NOT NULL DEFAULT 0,
    next_attempt_at     TEXT,
    last_attempt_started_at TEXT
);

-- The hub pages the scraper tracks (package watch). web-ui-api manages the
-- rows; the scraper reads them and seeds the table once from
-- TICKETLINE_HUB_PAGES.
CREATE TABLE IF NOT EXISTS watches (
    slug     TEXT PRIMARY KEY,
    label    TEXT NOT NULL DEFAULT '',
    enabled  BOOLEAN NOT NULL DEFAULT 1,
    added_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);


-- Sessions the parser rejected: left alone until until (UTC), then fetched again.
CREATE TABLE IF NOT EXISTS skipped_sessions (
    event_id INTEGER PRIMARY KEY,
    reason   TEXT NOT NULL,
    until    TEXT NOT NULL
);

-- The scraper's run log: one row per hub per run, JSON as the runs package writes it.
CREATE TABLE IF NOT EXISTS scraper_runs (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    created_at TEXT NOT NULL
);

-- The weekly digests sent, by ISO week, so one goes out per week.
CREATE TABLE IF NOT EXISTS digests (
    week    TEXT PRIMARY KEY,
    sent_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_notifications_event_id ON notifications(event_id);
CREATE INDEX IF NOT EXISTS idx_events_discovered_at ON events(discovered_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_notifications_event_delivery_seq ON notifications(event_id, delivery_seq);
CREATE UNIQUE INDEX IF NOT EXISTS idx_notifications_dedup ON notifications(event_id, channel, dedup_key);
CREATE INDEX IF NOT EXISTS idx_notifications_due ON notifications(next_attempt_at) WHERE status = 'pending';
