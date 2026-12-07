CREATE TABLE IF NOT EXISTS learned_workflow_profile (
    name text PRIMARY KEY CHECK (name ~ '^[a-z][a-z0-9_-]{0,47}$'),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS learned_workflow_example (
    sequence bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name text NOT NULL REFERENCES learned_workflow_profile(name),
    example_id text NOT NULL,
    split text NOT NULL CHECK (split IN ('training','holdout')),
    input_sha256 text NOT NULL,
    input text NOT NULL CHECK (octet_length(input) <= 1024),
    expected text NOT NULL CHECK (octet_length(expected) <= 1024),
    received_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (name, example_id),
    UNIQUE (name, input_sha256)
);

CREATE INDEX IF NOT EXISTS learned_workflow_example_set ON learned_workflow_example(name,split,sequence);

CREATE TABLE IF NOT EXISTS learned_workflow_release (
    id text PRIMARY KEY,
    name text NOT NULL REFERENCES learned_workflow_profile(name),
    run_id bigint NOT NULL REFERENCES evolution_run(id),
    prior_release text,
    manifest bytea NOT NULL,
    signature bytea NOT NULL,
    UNIQUE (name,id),
    UNIQUE (name,run_id),
    FOREIGN KEY (name,prior_release) REFERENCES learned_workflow_release(name,id)
);

CREATE TABLE IF NOT EXISTS learned_workflow_state (
    name text PRIMARY KEY REFERENCES learned_workflow_profile(name),
    active_release text,
    generation bigint NOT NULL DEFAULT 0,
    frozen boolean NOT NULL DEFAULT false,
    holdout_cursor bigint NOT NULL DEFAULT 0,
    FOREIGN KEY (name,active_release) REFERENCES learned_workflow_release(name,id)
);

CREATE TABLE IF NOT EXISTS learned_workflow_review (
    name text NOT NULL REFERENCES learned_workflow_profile(name),
    run_id bigint NOT NULL REFERENCES evolution_run(id),
    training_count int NOT NULL,
    holdout_count int NOT NULL,
    baseline_matches int NOT NULL,
    challenger_matches int NOT NULL,
    action text NOT NULL CHECK (action IN ('awaiting_examples','unchanged','rejected','promoted','automatic_rollback','frozen')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (name,run_id)
);

CREATE TABLE IF NOT EXISTS learned_workflow_event (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name text NOT NULL REFERENCES learned_workflow_profile(name),
    generation bigint NOT NULL,
    from_release text,
    to_release text,
    action text NOT NULL CHECK (action IN ('promoted','automatic_rollback','rollback','resume')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (name,generation),
    FOREIGN KEY (name,from_release) REFERENCES learned_workflow_release(name,id),
    FOREIGN KEY (name,to_release) REFERENCES learned_workflow_release(name,id)
);
