CREATE TABLE IF NOT EXISTS evolver_deployment (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    candidate text NOT NULL,
    baseline text NOT NULL,
    phase text NOT NULL CHECK (phase IN ('pending', 'shadow', 'canary', 'stable', 'rolled_back')),
    target text NOT NULL CHECK (target IN ('shadow', 'canary', 'stable', 'rolled_back')),
    version bigint NOT NULL DEFAULT 1 CHECK (version > 0),
    current boolean NOT NULL DEFAULT true,
    gate text NOT NULL DEFAULT 'waiting' CHECK (gate IN ('waiting', 'healthy', 'unhealthy', 'unavailable')),
    misses integer NOT NULL DEFAULT 0 CHECK (misses >= 0),
    phase_since timestamptz NOT NULL DEFAULT now(),
    checked_at timestamptz,
    next_probe_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS evolver_deployment_one_current
    ON evolver_deployment (current) WHERE current;

ALTER TABLE evolver_deployment ADD COLUMN IF NOT EXISTS shadow_dwell_seconds bigint NOT NULL DEFAULT 0 CHECK (shadow_dwell_seconds >= 0);
ALTER TABLE evolver_deployment ADD COLUMN IF NOT EXISTS canary_dwell_seconds bigint NOT NULL DEFAULT 0 CHECK (canary_dwell_seconds >= 0);

CREATE TABLE IF NOT EXISTS evolver_deployment_request (
    request_key text PRIMARY KEY,
    payload_hash text NOT NULL,
    deployment_id bigint NOT NULL REFERENCES evolver_deployment(id)
);

CREATE TABLE IF NOT EXISTS evolver_deployment_event (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    deployment_id bigint NOT NULL REFERENCES evolver_deployment(id),
    version bigint NOT NULL,
    action text NOT NULL,
    reason text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
