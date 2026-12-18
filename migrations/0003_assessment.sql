-- Linear project IDs the agent may work in. Empty allows none.
ALTER TABLE integration_connections ADD COLUMN allowed_project_ids text[] NOT NULL DEFAULT '{}';

-- Intake's latest decision: delegated, not_delegated, or project_not_allowed.
ALTER TABLE workflows ADD COLUMN eligibility text;

-- Follow-up messages attach to their workflow and keep the text later phases act on.
ALTER TABLE deliveries
    ADD COLUMN workflow_id uuid REFERENCES workflows (id),
    ADD COLUMN context jsonb;
