package store

import (
	"context"
	"database/sql"
	"errors"
)

// ProjectRepository returns the mapped GitHub repository (owner/name) for a
// Linear project on the connection, or ("", false, nil) when unset or when
// projectID is empty.
func (s Store) ProjectRepository(ctx context.Context, connectionID, projectID string) (repo string, found bool, err error) {
	if projectID == "" {
		return "", false, nil
	}
	err = s.DB.QueryRowContext(ctx, `SELECT repository FROM project_repositories
		WHERE connection_id = $1 AND project_id = $2`, connectionID, projectID).Scan(&repo)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return repo, err == nil, err
}

// SetProjectRepository upserts the GitHub repository (owner/name) mapped to a
// Linear project on the connection.
func (s Store) SetProjectRepository(ctx context.Context, connectionID, projectID, repository string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO project_repositories (connection_id, project_id, repository)
		VALUES ($1, $2, $3)
		ON CONFLICT (connection_id, project_id) DO UPDATE SET repository = EXCLUDED.repository`,
		connectionID, projectID, repository)
	return err
}
