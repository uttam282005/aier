-- One coding attempt: the agent's patch against a pinned base, kept so a
-- fresh worker can publish it without rerunning the agent.
CREATE TABLE attempts (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workflow_id uuid NOT NULL REFERENCES workflows (id),
    base_sha text NOT NULL,
    patch text NOT NULL,
    summary text NOT NULL,
    usage jsonb,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- The single required change for a ticket during the pilot: one branch, one PR.
CREATE TABLE changes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workflow_id uuid NOT NULL UNIQUE REFERENCES workflows (id),
    attempt_id uuid NOT NULL REFERENCES attempts (id),
    repository text NOT NULL,          -- owner/name
    branch text NOT NULL,
    pr_number integer,
    pr_node_id text,
    pr_url text,
    head_sha text,                     -- the verified head auto-merge is pinned to
    merge_sha text,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (repository, branch)
);

CREATE UNIQUE INDEX changes_pr ON changes (repository, pr_number);
