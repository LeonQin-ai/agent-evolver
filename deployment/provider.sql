CREATE TABLE IF NOT EXISTS evolver_provider_channel (
    name text PRIMARY KEY,
    stable_release text NOT NULL,
    deployment_id bigint,
    candidate text,
    baseline text,
    phase text NOT NULL CHECK (phase IN ('pending','shadow','canary','stable','rolled_back'))
);

CREATE TABLE IF NOT EXISTS evolver_provider_receipt (
    operation_id text PRIMARY KEY,
    payload_hash text NOT NULL,
    phase text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
