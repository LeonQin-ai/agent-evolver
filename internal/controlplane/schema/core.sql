CREATE TABLE IF NOT EXISTS evolution_run (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    trigger_key text NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now(),
    completed_at timestamptz
);

ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS priority smallint NOT NULL DEFAULT 0;
ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS cancelled_at timestamptz;
ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS failed_at timestamptz;
ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS failure_reason text;
ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS budget_deadline timestamptz;
UPDATE evolution_run SET budget_deadline=created_at+interval '4 hours' WHERE budget_deadline IS NULL;
ALTER TABLE evolution_run ALTER COLUMN budget_deadline SET DEFAULT (now()+interval '4 hours');
ALTER TABLE evolution_run ALTER COLUMN budget_deadline SET NOT NULL;
ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS budget_max_candidates smallint NOT NULL DEFAULT 3
    CHECK (budget_max_candidates BETWEEN 1 AND 3);
ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS budget_max_sandboxes smallint NOT NULL DEFAULT 8
    CHECK (budget_max_sandboxes BETWEEN 1 AND 8);
ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS budget_max_archive_bytes bigint NOT NULL DEFAULT 536870912
    CHECK (budget_max_archive_bytes BETWEEN 1048576 AND 536870912);

CREATE TABLE IF NOT EXISTS evolution_trace (
    id text PRIMARY KEY,
    category text NOT NULL,
    succeeded boolean NOT NULL,
    retry_succeeded boolean,
    received_at timestamptz NOT NULL DEFAULT now(),
    CHECK (retry_succeeded IS NULL OR NOT succeeded)
);

CREATE TABLE IF NOT EXISTS evolution_trace_cursor (
    source text PRIMARY KEY,
    endpoint text NOT NULL,
    cursor text NOT NULL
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

DO $$ BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid='evolution_task'::regclass
        AND conname='evolution_task_state_v2_check') THEN
        ALTER TABLE evolution_task DROP CONSTRAINT IF EXISTS evolution_task_state_check;
        ALTER TABLE evolution_task ADD CONSTRAINT evolution_task_state_v2_check
            CHECK (state IN ('pending','completed','failed'));
    END IF;
END $$;
ALTER TABLE evolution_task ADD COLUMN IF NOT EXISTS attempts int NOT NULL DEFAULT 0 CHECK (attempts >= 0);
ALTER TABLE evolution_task ADD COLUMN IF NOT EXISTS retry_at timestamptz NOT NULL DEFAULT 'epoch';
ALTER TABLE evolution_task ADD COLUMN IF NOT EXISTS max_attempts int NOT NULL DEFAULT 3 CHECK (max_attempts BETWEEN 1 AND 8);
ALTER TABLE evolution_task ADD COLUMN IF NOT EXISTS timeout_ms int NOT NULL DEFAULT 5000 CHECK (timeout_ms BETWEEN 250 AND 10000);

CREATE INDEX IF NOT EXISTS evolution_trace_received ON evolution_trace(received_at DESC, id);
CREATE INDEX IF NOT EXISTS evolution_run_pending ON evolution_run(id) WHERE completed_at IS NULL;
CREATE INDEX IF NOT EXISTS evolution_run_ready ON evolution_run(priority DESC, id)
    WHERE completed_at IS NULL AND cancelled_at IS NULL;
CREATE INDEX IF NOT EXISTS evolution_run_daily ON evolution_run(id DESC) WHERE trigger_key LIKE 'daily:%';
CREATE INDEX IF NOT EXISTS evolution_run_budget_deadline ON evolution_run(budget_deadline, id)
    WHERE completed_at IS NULL AND cancelled_at IS NULL AND failed_at IS NULL;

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

ALTER TABLE capability_channel_event ADD COLUMN IF NOT EXISTS source text NOT NULL DEFAULT 'operator'
    CHECK (source IN ('operator','automatic_daily'));
ALTER TABLE capability_channel_event ADD COLUMN IF NOT EXISTS reason text;

CREATE TABLE IF NOT EXISTS capability_release_evidence (
    release_id text NOT NULL REFERENCES capability_release(id),
    trace_id text NOT NULL UNIQUE REFERENCES evolution_trace(id),
    PRIMARY KEY (release_id, trace_id)
);

CREATE TABLE IF NOT EXISTS capability_health_review (
    run_id bigint PRIMARY KEY REFERENCES evolution_run(id),
    release_id text NOT NULL REFERENCES capability_release(id),
    observed int NOT NULL CHECK (observed >= 4),
    recovered int NOT NULL CHECK (recovered BETWEEN 0 AND observed),
    action text NOT NULL CHECK (action IN ('retain','rollback')),
    reviewed_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS capability_health_evidence (
    trace_id text PRIMARY KEY REFERENCES evolution_trace(id),
    run_id bigint NOT NULL REFERENCES capability_health_review(run_id)
);

CREATE TABLE IF NOT EXISTS evolution_lesson (
    run_id bigint PRIMARY KEY REFERENCES evolution_run(id),
    category text NOT NULL,
    lesson jsonb NOT NULL
);

-- Legacy lessons remain available for operator review but are not verified
-- automatically, even if an evidence identity was authenticated later on.
ALTER TABLE evolution_lesson ADD COLUMN IF NOT EXISTS proof_version smallint NOT NULL DEFAULT 0
    CHECK (proof_version IN (0,1));
ALTER TABLE evolution_lesson ADD COLUMN IF NOT EXISTS revoked_at timestamptz;
ALTER TABLE evolution_lesson ADD COLUMN IF NOT EXISTS revoke_reason text;
UPDATE evolution_task SET dependencies=dependencies || ARRAY['collect']
    WHERE name='learn' AND state='pending' AND NOT 'collect'=ANY(dependencies);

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

CREATE TABLE IF NOT EXISTS evolution_research_publication (
    run_id bigint PRIMARY KEY REFERENCES evolution_research_job(run_id),
    attempts integer NOT NULL CHECK (attempts >= 1),
    lease_until timestamptz,
    next_attempt timestamptz,
    candidate_release text CHECK (candidate_release ~ '^[0-9a-f]{64}$'),
    github_dispatched boolean NOT NULL DEFAULT false,
    completed_at timestamptz,
    last_error text CHECK (last_error IN ('approval_or_source','github_dispatch'))
);

ALTER TABLE evolution_research_job ADD COLUMN IF NOT EXISTS performance_signal jsonb;
ALTER TABLE evolution_research_job ADD COLUMN IF NOT EXISTS candidate_versions smallint NOT NULL DEFAULT 0
    CHECK (candidate_versions BETWEEN 0 AND 3);
ALTER TABLE evolution_research_job ADD COLUMN IF NOT EXISTS plan_sha256 text;
ALTER TABLE evolution_research_job ADD COLUMN IF NOT EXISTS sandbox_dispatches smallint NOT NULL DEFAULT 0
    CHECK (sandbox_dispatches BETWEEN 0 AND 8);
ALTER TABLE evolution_research_job ADD COLUMN IF NOT EXISTS sandbox_archive_bytes bigint NOT NULL DEFAULT 0
    CHECK (sandbox_archive_bytes BETWEEN 0 AND 536870912);
ALTER TABLE evolution_research_job ADD COLUMN IF NOT EXISTS sandbox_reserved_until timestamptz;

CREATE TABLE IF NOT EXISTS evolution_research_memory (
    run_id bigint PRIMARY KEY REFERENCES evolution_research_job(run_id) ON DELETE CASCADE,
    scope_sha256 text NOT NULL CHECK (scope_sha256 ~ '^[a-f0-9]{64}$'),
    evaluation_sha256 text NOT NULL CHECK (evaluation_sha256 ~ '^[a-f0-9]{64}$'),
    finding jsonb NOT NULL CHECK (jsonb_typeof(finding)='object'),
    UNIQUE(scope_sha256,evaluation_sha256)
);

CREATE INDEX IF NOT EXISTS evolution_research_memory_scope ON evolution_research_memory(scope_sha256,run_id DESC);

ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS strategy_revision bigint NOT NULL DEFAULT 0;
ALTER TABLE evolution_run ADD COLUMN IF NOT EXISTS strategy_generation bigint NOT NULL DEFAULT 0;
ALTER TABLE evolution_trace ADD COLUMN IF NOT EXISTS trusted_evidence boolean NOT NULL DEFAULT false;
ALTER TABLE evolution_trace ADD COLUMN IF NOT EXISTS metrics jsonb;
ALTER TABLE evolution_trace ADD COLUMN IF NOT EXISTS operation text NOT NULL DEFAULT ''
    CHECK (operation = '' OR (operation = 'file_read_retry' AND trusted_evidence
        AND category = 'tool' AND NOT succeeded AND retry_succeeded IS NOT NULL));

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

CREATE TABLE IF NOT EXISTS evolution_lesson_revocation (
    destination text NOT NULL,
    run_id bigint NOT NULL REFERENCES evolution_lesson(run_id),
    attempts integer NOT NULL CHECK (attempts > 0),
    next_attempt timestamptz NOT NULL,
    delivered_at timestamptz,
    last_status integer NOT NULL,
    PRIMARY KEY (destination,run_id)
);

CREATE TABLE IF NOT EXISTS evolution_progress_event (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id bigint NOT NULL REFERENCES evolution_run(id) ON DELETE CASCADE,
    scope text NOT NULL CHECK (scope IN ('run','task','automatic')),
    stage text NOT NULL CHECK (stage ~ '^[a-z][a-z0-9_]{0,47}$'),
    event text NOT NULL CHECK (event IN ('queued','started','completed','failed','cancelled')),
    attempt integer CHECK (attempt > 0),
    occurred_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX IF NOT EXISTS evolution_progress_event_run ON evolution_progress_event(run_id, id);

CREATE OR REPLACE FUNCTION record_evolution_progress_event_at(
    p_run_id bigint, p_scope text, p_stage text, p_event text, p_attempt integer, p_at timestamptz
) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    -- Allocate the cursor only after taking the run's transaction lock so
    -- concurrent commits cannot make an earlier cursor visible too late.
    PERFORM pg_advisory_xact_lock(hashtextextended('evolver.run-progress/' || p_run_id, 0));
    INSERT INTO evolution_progress_event(run_id, scope, stage, event, attempt, occurred_at)
    VALUES (p_run_id, p_scope, p_stage, p_event, p_attempt, COALESCE(p_at, clock_timestamp()));
END;
$$;

CREATE OR REPLACE FUNCTION record_evolution_progress_event(
    p_run_id bigint, p_scope text, p_stage text, p_event text, p_attempt integer
) RETURNS void LANGUAGE sql AS $$
    SELECT record_evolution_progress_event_at(p_run_id, p_scope, p_stage, p_event, p_attempt, NULL);
$$;

CREATE OR REPLACE FUNCTION capture_evolution_progress_event()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME = 'evolution_run' THEN
        IF TG_OP = 'INSERT' THEN
            PERFORM record_evolution_progress_event(NEW.id, 'run', 'run', 'queued', NULL);
        ELSIF OLD.completed_at IS NULL AND NEW.completed_at IS NOT NULL THEN
            PERFORM record_evolution_progress_event(NEW.id, 'run', 'run', 'completed', NULL);
        ELSIF OLD.cancelled_at IS NULL AND NEW.cancelled_at IS NOT NULL THEN
            PERFORM record_evolution_progress_event(NEW.id, 'run', 'run', 'cancelled', NULL);
        ELSIF OLD.failed_at IS NULL AND NEW.failed_at IS NOT NULL THEN
            PERFORM record_evolution_progress_event(NEW.id, 'run', 'run', 'failed', NULL);
        END IF;
    ELSIF TG_TABLE_NAME = 'evolution_task' THEN
        IF OLD.state <> 'completed' AND NEW.state = 'completed' THEN
            PERFORM record_evolution_progress_event(NEW.run_id, 'task', NEW.name, 'completed', NULL);
        END IF;
    ELSIF TG_TABLE_NAME = 'evolution_research_job' THEN
        IF TG_OP = 'INSERT' THEN
            PERFORM record_evolution_progress_event(NEW.run_id, 'automatic', 'automatic_research', 'queued', NULL);
        ELSIF NEW.state <> OLD.state OR NEW.attempts <> OLD.attempts THEN
            IF NEW.state = 'running' THEN
                PERFORM record_evolution_progress_event(NEW.run_id, 'automatic', 'automatic_research', 'started', NEW.attempts);
            ELSIF NEW.state IN ('completed','failed') THEN
                PERFORM record_evolution_progress_event(NEW.run_id, 'automatic', 'automatic_research', NEW.state, NULLIF(NEW.attempts, 0));
            END IF;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS evolution_run_progress_event ON evolution_run;
CREATE TRIGGER evolution_run_progress_event
    AFTER INSERT OR UPDATE OF completed_at, cancelled_at, failed_at ON evolution_run
    FOR EACH ROW EXECUTE FUNCTION capture_evolution_progress_event();

DROP TRIGGER IF EXISTS evolution_task_progress_event ON evolution_task;
CREATE TRIGGER evolution_task_progress_event
    AFTER UPDATE OF state ON evolution_task
    FOR EACH ROW EXECUTE FUNCTION capture_evolution_progress_event();

DROP TRIGGER IF EXISTS evolution_research_progress_event ON evolution_research_job;
CREATE TRIGGER evolution_research_progress_event
    AFTER INSERT OR UPDATE OF state, attempts ON evolution_research_job
    FOR EACH ROW EXECUTE FUNCTION capture_evolution_progress_event();
