CREATE TABLE installations (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid()
);

CREATE TABLE integration_connections (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    installation_id uuid NOT NULL REFERENCES installations (id),
    provider text NOT NULL,
    role text NOT NULL,
    external_account_id text NOT NULL
);

CREATE TABLE resource_references (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    connection_id uuid NOT NULL REFERENCES integration_connections (id),
    resource_kind text NOT NULL,
    external_id text NOT NULL,
    UNIQUE (connection_id, resource_kind, external_id)
);
