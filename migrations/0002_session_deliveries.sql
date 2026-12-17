CREATE TABLE session_deliveries (
    connection_id uuid NOT NULL REFERENCES integration_connections (id),
    delivery_id text NOT NULL,
    issue_id text NOT NULL,
    session_id text NOT NULL,
    app_user_id text NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    processed_at timestamptz,
    PRIMARY KEY (connection_id, delivery_id)
);

CREATE INDEX session_deliveries_pending ON session_deliveries (received_at)
WHERE processed_at IS NULL;
