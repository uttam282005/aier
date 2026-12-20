-- Phase 4: authorized Linear actors, suspension tokens for pause/takeover,
-- and head-SHA-bound approvals for consequential changes.

ALTER TABLE integration_connections
    ADD COLUMN authorized_actor_ids text[] NOT NULL DEFAULT '{}';

ALTER TABLE workflows DROP CONSTRAINT workflows_lifecycle_check,
    ADD CONSTRAINT workflows_lifecycle_check CHECK (lifecycle IN
        ('intake', 'active', 'paused', 'takeover', 'suspended', 'completing', 'completed', 'redirected', 'cancelled'));

CREATE TABLE suspensions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workflow_id uuid NOT NULL REFERENCES workflows (id),
    kind text NOT NULL CHECK (kind IN ('pause', 'takeover')),
    control_version bigint NOT NULL,
    active boolean NOT NULL DEFAULT true,
    created_by text NOT NULL DEFAULT '',
    source_delivery_id text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX suspensions_active_workflow ON suspensions (workflow_id) WHERE active;

CREATE TABLE approvals (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workflow_id uuid NOT NULL REFERENCES workflows (id),
    request_kind text NOT NULL,
    reason text NOT NULL,
    head_sha text NOT NULL,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'invalidated')),
    decided_by text NOT NULL DEFAULT '',
    source_delivery_id text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    decided_at timestamptz
);

CREATE INDEX approvals_workflow ON approvals (workflow_id, created_at DESC);
