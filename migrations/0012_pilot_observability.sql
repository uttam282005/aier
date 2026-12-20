-- Add human-readable issue identifiers and outside-push tracking for pilot reporting.
ALTER TABLE workflows
    ADD COLUMN IF NOT EXISTS issue_identifier text;

ALTER TABLE changes
    ADD COLUMN IF NOT EXISTS human_code_detected boolean NOT NULL DEFAULT false;
