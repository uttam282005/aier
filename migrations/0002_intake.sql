-- One connection per provider account and role, so a delivery resolves to exactly one.
CREATE UNIQUE INDEX integration_connections_account
    ON integration_connections (provider, role, external_account_id);

CREATE TABLE deliveries (
    connection_id uuid NOT NULL REFERENCES integration_connections (id),
    delivery_id text NOT NULL,
    kind text NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (connection_id, delivery_id)
);

CREATE TABLE workflows (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ticket_reference_id uuid NOT NULL UNIQUE REFERENCES resource_references (id),
    lifecycle text NOT NULL DEFAULT 'intake' CHECK (lifecycle IN
        ('intake', 'active', 'suspended', 'completing', 'completed', 'redirected', 'cancelled')),
    control_version bigint NOT NULL DEFAULT 1,
    scope_version bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE ticket_conversations (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workflow_id uuid NOT NULL REFERENCES workflows (id),
    conversation_reference_id uuid NOT NULL UNIQUE REFERENCES resource_references (id),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE jobs (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workflow_id uuid REFERENCES workflows (id),
    job_key text NOT NULL UNIQUE, -- one logical job per key, however often it is scheduled
    kind text NOT NULL,
    params jsonb NOT NULL,
    priority integer NOT NULL DEFAULT 0,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'done')),
    ready_at timestamptz NOT NULL DEFAULT now(),
    attempts integer NOT NULL DEFAULT 0,
    lease_token uuid,
    lease_expires_at timestamptz,
    result text,
    last_error text,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX jobs_due ON jobs (priority DESC, ready_at) WHERE status = 'pending';
