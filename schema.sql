CREATE TABLE IF NOT EXISTS evolution_run (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    trigger_key text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now(),
    completed_at timestamptz
);

ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS priority smallint NOT NULL DEFAULT 0;
ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS cancelled_at timestamptz;

CREATE TABLE IF NOT EXISTS evolution_trace (
    id text PRIMARY KEY,
    category text NOT NULL,
    succeeded boolean NOT NULL,
    retry_succeeded boolean,
    received_at timestamptz NOT NULL DEFAULT now(),
    CHECK (retry_succeeded IS NULL OR NOT succeeded)
);

CREATE TABLE IF NOT EXISTS evolution_task (
    run_id bigint NOT NULL REFERENCES evolution_run(id),
    name text NOT NULL,
    dependencies text[] NOT NULL,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'completed')),
    result jsonb,
    completed_at timestamptz,
    PRIMARY KEY (run_id, name),
    CHECK ((state = 'completed') = (result IS NOT NULL AND completed_at IS NOT NULL))
);

CREATE INDEX IF NOT EXISTS evolution_trace_received ON evolution_trace(received_at DESC, id);
CREATE INDEX IF NOT EXISTS evolution_run_pending ON evolution_run(id) WHERE completed_at IS NULL;
CREATE INDEX IF NOT EXISTS evolution_run_ready ON evolution_run(priority DESC, id)
    WHERE completed_at IS NULL AND cancelled_at IS NULL;

CREATE TABLE IF NOT EXISTS capability_release (
    id text PRIMARY KEY,
    run_id bigint NOT NULL UNIQUE REFERENCES evolution_run(id),
    manifest bytea NOT NULL,
    signature bytea NOT NULL
);

CREATE TABLE IF NOT EXISTS capability_channel (
    name text PRIMARY KEY,
    release_id text REFERENCES capability_release(id)
);

INSERT INTO capability_channel(name) VALUES ('local') ON CONFLICT DO NOTHING;

CREATE TABLE IF NOT EXISTS capability_channel_event (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    previous_release text REFERENCES capability_release(id),
    next_release text REFERENCES capability_release(id),
    action text NOT NULL CHECK (action IN ('activate','rollback')),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS evolution_lesson (
    run_id bigint PRIMARY KEY REFERENCES evolution_run(id),
    category text NOT NULL,
    lesson jsonb NOT NULL
);

CREATE TABLE IF NOT EXISTS evolution_research_job (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id bigint NOT NULL UNIQUE REFERENCES evolution_run(id),
    category text NOT NULL,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','running','completed','failed')),
    attempts smallint NOT NULL DEFAULT 0,
    lease_until timestamptz,
    artifact_path text,
    selected text,
    error text
);

ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS strategy_revision bigint NOT NULL DEFAULT 0;
ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS strategy_generation bigint NOT NULL DEFAULT 0;
ALTER TABLE evolution_trace ADD COLUMN IF NOT EXISTS trusted_evidence boolean NOT NULL DEFAULT false;

CREATE TABLE IF NOT EXISTS evolution_strategy (
    revision bigint PRIMARY KEY,
    parent_revision bigint REFERENCES evolution_strategy(revision),
    min_failures smallint NOT NULL CHECK (min_failures IN (2, 3, 5)),
    report jsonb,
    created_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO evolution_strategy(revision,min_failures) VALUES (0,2) ON CONFLICT DO NOTHING;

CREATE TABLE IF NOT EXISTS evolution_strategy_channel (
    name text PRIMARY KEY,
    revision bigint NOT NULL REFERENCES evolution_strategy(revision),
    generation bigint NOT NULL DEFAULT 0,
    frozen boolean NOT NULL DEFAULT false
);

INSERT INTO evolution_strategy_channel(name,revision) VALUES ('discovery',0) ON CONFLICT DO NOTHING;

CREATE TABLE IF NOT EXISTS evolution_strategy_consumed (
    trace_id text PRIMARY KEY REFERENCES evolution_trace(id),
    run_id bigint NOT NULL REFERENCES evolution_run(id)
);

CREATE TABLE IF NOT EXISTS evolution_strategy_event (
    generation bigint PRIMARY KEY,
    from_revision bigint NOT NULL REFERENCES evolution_strategy(revision),
    to_revision bigint NOT NULL REFERENCES evolution_strategy(revision),
    action text NOT NULL CHECK (action IN ('promote','rollback','resume')),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS evolution_lesson_delivery (
    destination text NOT NULL,
    run_id bigint NOT NULL REFERENCES evolution_lesson(run_id),
    attempts integer NOT NULL DEFAULT 0,
    next_attempt timestamptz NOT NULL DEFAULT now(),
    delivered_at timestamptz,
    last_status integer NOT NULL DEFAULT 0,
    PRIMARY KEY (destination,run_id)
);

ALTER TABLE evolution_lesson_delivery ADD COLUMN IF NOT EXISTS record_id text;
