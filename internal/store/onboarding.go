package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// SetupLinear creates or reuses a Linear tracker connection for orgID and
// ensures projectID is present in allowed_project_ids.
func (s Store) SetupLinear(ctx context.Context, orgID, projectID string) (installationID, connectionID string, err error) {
	if orgID == "" || projectID == "" {
		return "", "", errors.New("organization ID and project ID are required")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()

	err = tx.QueryRowContext(ctx, `SELECT id, installation_id FROM integration_connections
		WHERE provider = 'linear' AND role = 'tracker' AND external_account_id = $1`, orgID).Scan(&connectionID, &installationID)
	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.QueryRowContext(ctx, `INSERT INTO installations DEFAULT VALUES RETURNING id`).Scan(&installationID); err != nil {
			return "", "", err
		}
		if err := tx.QueryRowContext(ctx, `INSERT INTO integration_connections (installation_id, provider, role, external_account_id, allowed_project_ids)
			VALUES ($1, 'linear', 'tracker', $2, ARRAY[$3]::text[]) RETURNING id`, installationID, orgID, projectID).Scan(&connectionID); err != nil {
			return "", "", err
		}
		return installationID, connectionID, tx.Commit()
	}
	if err != nil {
		return "", "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE integration_connections
		SET allowed_project_ids = CASE WHEN $2 = ANY (allowed_project_ids) THEN allowed_project_ids ELSE array_append(allowed_project_ids, $2) END
		WHERE id = $1`, connectionID, projectID); err != nil {
		return "", "", err
	}
	return installationID, connectionID, tx.Commit()
}

// SetupGitHub creates or reuses a GitHub code_host connection for
// ghInstallationID under installationID (or the single existing installation
// when installationID is empty).
func (s Store) SetupGitHub(ctx context.Context, installationID, ghInstallationID string) (connectionID string, err error) {
	if ghInstallationID == "" {
		return "", errors.New("GitHub installation ID is required")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	err = tx.QueryRowContext(ctx, `SELECT id FROM integration_connections
		WHERE provider = 'github' AND role = 'code_host' AND external_account_id = $1`, ghInstallationID).Scan(&connectionID)
	if err == nil {
		return connectionID, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if installationID == "" {
		installationID, err = singleInstallation(ctx, tx)
		if err != nil {
			return "", err
		}
	}
	if err := tx.QueryRowContext(ctx, `INSERT INTO integration_connections (installation_id, provider, role, external_account_id)
		VALUES ($1, 'github', 'code_host', $2) RETURNING id`, installationID, ghInstallationID).Scan(&connectionID); err != nil {
		return "", err
	}
	return connectionID, tx.Commit()
}

// AllowActor adds actorID to authorized_actor_ids on the Linear connection
// (or the single Linear connection when connectionID is empty).
func (s Store) AllowActor(ctx context.Context, connectionID, actorID string) error {
	if actorID == "" {
		return errors.New("actor ID is required")
	}
	if connectionID == "" {
		var err error
		if connectionID, err = s.singleLinearConnection(ctx); err != nil {
			return err
		}
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE integration_connections
		SET authorized_actor_ids = CASE WHEN $2 = ANY (authorized_actor_ids) THEN authorized_actor_ids ELSE array_append(authorized_actor_ids, $2) END
		WHERE id = $1 AND provider = 'linear'`, connectionID, actorID)
	return err
}

// MapProjectRepository maps projectID to repository ("owner/name") on the
// single Linear connection.
func (s Store) MapProjectRepository(ctx context.Context, projectID, repository string) error {
	if projectID == "" || !strings.Contains(repository, "/") {
		return errors.New("project ID and owner/name repository are required")
	}
	connectionID, err := s.singleLinearConnection(ctx)
	if err != nil {
		return err
	}
	return s.SetProjectRepository(ctx, connectionID, projectID, repository)
}

func (s Store) singleLinearConnection(ctx context.Context) (string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM integration_connections WHERE provider = 'linear' AND role = 'tracker' LIMIT 2`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch len(ids) {
	case 0:
		return "", errors.New("no Linear connection found; run `aier setup-linear` first")
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf("multiple Linear connections found; specify connection ID explicitly")
	}
}

func singleInstallation(ctx context.Context, tx *sql.Tx) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM installations LIMIT 2`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch len(ids) {
	case 0:
		return "", errors.New("no installation found; run `aier setup-linear` first")
	case 1:
		return ids[0], nil
	default:
		return "", errors.New("multiple installations found; pass the installation ID explicitly")
	}
}
