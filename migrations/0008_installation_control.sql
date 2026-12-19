-- Installation-wide pause blocks mutating job claims and code-merging writes
-- without altering individual tickets' lifecycles.
ALTER TABLE installations
    ADD COLUMN paused boolean NOT NULL DEFAULT false,
    ADD COLUMN control_version bigint NOT NULL DEFAULT 1,
    ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();
