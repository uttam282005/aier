-- Follow-up attempts (CI failures and PR review comments) link to their
-- triggering event and record the PR head SHA they were built on, so a stale
-- result can never overwrite a newer human push.
ALTER TABLE attempts
    ADD COLUMN kind text NOT NULL DEFAULT 'initial'
        CHECK (kind IN ('initial', 'ci_fix', 'review_fix')),
    ADD COLUMN parent_head_sha text,
    ADD COLUMN trigger_id uuid;

CREATE TABLE followup_events (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workflow_id uuid NOT NULL REFERENCES workflows (id),
    kind text NOT NULL CHECK (kind IN ('ci_fix', 'review_fix')),
    external_id text NOT NULL,
    head_sha text NOT NULL,
    comment_id bigint NOT NULL DEFAULT 0, -- REST review comment ID for threaded replies
    author text NOT NULL DEFAULT '',
    path text NOT NULL DEFAULT '',
    context text NOT NULL,
    action text NOT NULL DEFAULT '',     -- fix_and_resolve, reply_only, escalate
    reply_body text NOT NULL DEFAULT '',
    replied boolean NOT NULL DEFAULT false,
    resolved boolean NOT NULL DEFAULT false,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'done', 'skipped')),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workflow_id, kind, external_id)
);

CREATE INDEX followup_events_wf ON followup_events (workflow_id, created_at);

ALTER TABLE attempts
    ADD CONSTRAINT attempts_trigger_fk FOREIGN KEY (trigger_id) REFERENCES followup_events (id);
