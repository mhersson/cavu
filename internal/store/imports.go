package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Import is an issue of a project's repository that CAVU took in as a task.
type Import struct {
	ID, ProjectID, TaskID int64
	Repo                  string // the repository's identity: the forge's host and its id for the repository, which a rename keeps
	IssueID               int64  // the forge's id for the issue, which an edit or a reopen keeps
	Number                int
	URL                   string
	CreatedAt             time.Time // when the forge says the issue was created
}

const importColumns = `id, project_id, task_id, repo, issue_id, number, url, created_at`

func scanImport(sc scanner) (Import, error) {
	var (
		im      Import
		created int64
	)

	if err := sc.Scan(&im.ID, &im.ProjectID, &im.TaskID, &im.Repo, &im.IssueID, &im.Number, &im.URL, &created); err != nil {
		return Import{}, err
	}

	im.CreatedAt = time.UnixMilli(created)

	return im, nil
}

// ImportIssue stores the issue im as the new task t, with first as the task's
// first event, all in one transaction, and returns im with its ids and true,
// while the project has the import window w the look that found the issue
// read; another window is ErrWindowMoved, and nothing is written.
// When an import of the same repository and issue is stored already it writes
// nothing and returns that one and false, so a retry, a second delivery at the
// same time and a delivery after a restart all find the first. A removed or
// unknown project is ErrNotFound.
func (s *Store) ImportIssue(ctx context.Context, im Import, t Task, first Event, w ImportWindow) (Import, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Import{}, false, fmt.Errorf("import issue: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := windowHolds(ctx, tx, im.ProjectID, w); err != nil {
		return Import{}, false, fmt.Errorf("import issue: %w", err)
	}

	// The transaction holds the write lock from its start, so a second import
	// of the issue waits here and then finds this one.
	had, err := scanImport(tx.QueryRowContext(ctx, `SELECT `+importColumns+` FROM issue_imports WHERE repo = ? AND issue_id = ?`, im.Repo, im.IssueID))

	switch {
	case err == nil:
		return had, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return Import{}, false, fmt.Errorf("import issue: %w", err)
	}

	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now()
	}

	res, err := tx.ExecContext(ctx, `INSERT INTO tasks (project_id, title, body, requester,
		base_commit, reference, replay_id, overrides, created_at)
		SELECT id, ?, ?, ?, '', 0, 0, 'null', ? FROM projects WHERE id = ? AND removed_at IS NULL`,
		t.Title, t.Body, t.Requester, t.CreatedAt.UnixMilli(), im.ProjectID)
	if err != nil {
		return Import{}, false, fmt.Errorf("import issue: %w", err)
	}

	if err := rowsAffectedOrNotFound(res); err != nil {
		return Import{}, false, fmt.Errorf("import issue: project %d: %w", im.ProjectID, err)
	}

	if im.TaskID, err = res.LastInsertId(); err != nil {
		return Import{}, false, fmt.Errorf("import issue: %w", err)
	}

	if _, err := insertEvents(ctx, tx, im.TaskID, []Event{first}, nil); err != nil {
		return Import{}, false, fmt.Errorf("import issue: %w", err)
	}

	res, err = tx.ExecContext(ctx, `INSERT INTO issue_imports (project_id, repo, issue_id, number, url, created_at, task_id)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, im.ProjectID, im.Repo, im.IssueID, im.Number, im.URL, im.CreatedAt.UnixMilli(), im.TaskID)
	if err != nil {
		return Import{}, false, fmt.Errorf("import issue: %w", err)
	}

	if im.ID, err = res.LastInsertId(); err != nil {
		return Import{}, false, fmt.Errorf("import issue: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Import{}, false, fmt.Errorf("import issue: %w", err)
	}

	return im, true, nil
}

// Imports returns every import, oldest first.
func (s *Store) Imports(ctx context.Context) ([]Import, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+importColumns+` FROM issue_imports ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("imports: %w", err)
	}
	defer rows.Close()

	var out []Import

	for rows.Next() {
		im, err := scanImport(rows)
		if err != nil {
			return nil, fmt.Errorf("imports: %w", err)
		}

		out = append(out, im)
	}

	return out, rows.Err()
}

// ImportOf returns the import of the task, or ErrNotFound for a task not
// imported from an issue.
func (s *Store) ImportOf(ctx context.Context, taskID int64) (Import, error) {
	im, err := scanImport(s.db.QueryRowContext(ctx, `SELECT `+importColumns+` FROM issue_imports WHERE task_id = ?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return Import{}, ErrNotFound
	}

	if err != nil {
		return Import{}, fmt.Errorf("import of task %d: %w", taskID, err)
	}

	return im, nil
}
