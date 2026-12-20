-- Per-Linear-project GitHub repository mapping (owner/name).
CREATE TABLE project_repositories (
    connection_id uuid NOT NULL REFERENCES integration_connections (id),
    project_id text NOT NULL,
    repository text NOT NULL, -- owner/name
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (connection_id, project_id)
);
