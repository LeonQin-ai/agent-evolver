CREATE TABLE IF NOT EXISTS evolver_traffic_channel (
    name text PRIMARY KEY,
    stable_release text NOT NULL,
    deployment_id bigint NOT NULL DEFAULT 0,
    candidate text NOT NULL DEFAULT '',
    baseline text NOT NULL DEFAULT '',
    phase text NOT NULL CHECK (phase IN ('pending','shadow','canary','stable','rolled_back')),
    revision bigint NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS evolver_traffic_receipt (
    operation_id text PRIMARY KEY,
    payload_hash text NOT NULL,
    phase text NOT NULL
);
