-- Each plan the agent made for a ticket. The latest 'proceed' plan is the
-- accepted scope its coding attempt works to; the others record why work
-- stopped, waiting for an answer or redirected.
CREATE TABLE scopes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workflow_id uuid NOT NULL REFERENCES workflows (id),
    decision text NOT NULL CHECK (decision IN ('proceed', 'clarify', 'too_large', 'redirect', 'incident')),
    intended_behavior text NOT NULL,
    acceptance_criteria text[] NOT NULL,
    message text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX scopes_workflow ON scopes (workflow_id, created_at);
