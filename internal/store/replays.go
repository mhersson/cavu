package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Replay holds the requested overrides and image. Each item records what ran.
type Replay struct {
	ID        int64
	Name      string
	Image     string
	Config    map[string]string
	StartedAt time.Time
	EndedAt   *time.Time
}

// ReplayItem is the outcome of one source task's shadow task within a replay.
type ReplayItem struct {
	ReplayDetails
	ReplayID, SourceTaskID, TaskID int64
	Verify                         string // passed, failed, timeout, waived, or "" when the run did not reach verify
	Stop                           string // stop reason, "" if none
	Asked                          int    // the questions the shadow's sessions asked
	Turns                          int
	Tokens                         int64
	CostEstimateUSD                float64
	Duration                       time.Duration
	DiffPath                       string
	Inputs                         ReplayInputs // read from the shadow task
}

// ReplayDetails holds the effective choices and observations for a shadow.
// A missing harness means the replay predates these measurements.
type ReplayDetails struct {
	Harness             string          `json:"harness"`
	Mode                string          `json:"mode"`
	Image               string          `json:"image"`
	Versions            []string        `json:"versions"`
	Model               string          `json:"model_work"`
	Effort              string          `json:"effort_work"`
	ReviewModel         string          `json:"model_review"`
	ReviewEffort        string          `json:"effort_review"`
	StrongModel         string          `json:"model_strong"`
	StrongEffort        string          `json:"effort_strong"`
	Switches            map[string]bool `json:"switches"`
	Active              time.Duration   `json:"active_ns"` // sessions and reviews, including those before an answer
	CostMissingSessions int             `json:"cost_missing_sessions,omitempty"`
	Unanswered          int             `json:"unanswered"`
	Review              string          `json:"review"` // latest review outcome
	Findings            int             `json:"findings"`
	OpenFindings        int             `json:"open_findings"`
}

// ReplayInputs are the parts of the assignment copied to a shadow that affect its run.
type ReplayInputs struct {
	Title, Body, BaseCommit string
	Images                  string // ordered JSON arrays of name, media type and content hash
}

// CreateReplay inserts r and returns it with its id; a zero StartedAt becomes now.
func (s *Store) CreateReplay(ctx context.Context, r Replay) (Replay, error) {
	if r.StartedAt.IsZero() {
		r.StartedAt = time.Now()
	}

	config, err := json.Marshal(r.Config)
	if err != nil {
		return Replay{}, fmt.Errorf("encode replay: %w", err)
	}

	res, err := s.db.ExecContext(ctx, `INSERT INTO replays (name, config, image, started_at, ended_at) VALUES (?, ?, ?, ?, ?)`,
		r.Name, string(config), r.Image, r.StartedAt.UnixMilli(), endedArg(r.EndedAt))
	if err != nil {
		return Replay{}, fmt.Errorf("create replay: %w", err)
	}

	r.ID, err = res.LastInsertId()
	if err != nil {
		return Replay{}, fmt.Errorf("create replay: %w", err)
	}

	return r, nil
}

// EndReplay marks the replay with id as ended at at, or returns ErrNotFound.
func (s *Store) EndReplay(ctx context.Context, id int64, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE replays SET ended_at = ? WHERE id = ?`, at.UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("end replay: %w", err)
	}

	return rowsAffectedOrNotFound(res)
}

// PutReplayItem inserts i, replacing the row for the same replay and source task.
func (s *Store) PutReplayItem(ctx context.Context, i ReplayItem) error {
	details, err := json.Marshal(i.ReplayDetails)
	if err != nil {
		return fmt.Errorf("encode replay item: %w", err)
	}

	if _, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO replay_items (replay_id, source_task_id,
		task_id, verify, stop, asked, turns, tokens, cost_estimate_usd, duration_ms, diff_path, details)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		i.ReplayID, i.SourceTaskID, i.TaskID, i.Verify, i.Stop, i.Asked, i.Turns, i.Tokens,
		i.CostEstimateUSD, i.Duration.Milliseconds(), i.DiffPath, string(details)); err != nil {
		return fmt.Errorf("put replay item: %w", err)
	}

	return nil
}

// ReplayItems returns the replay's items ordered by source task id.
func (s *Store) ReplayItems(ctx context.Context, replayID int64) ([]ReplayItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT i.replay_id, i.source_task_id, i.task_id, i.verify, i.stop, i.asked,
		i.turns, i.tokens, i.cost_estimate_usd,
		(SELECT COUNT(*) FROM events e WHERE e.task_id = i.task_id AND
			(json_extract(e.payload, '$.cost_missing') = 1 OR
			 EXISTS (SELECT 1 FROM usage WHERE event_id = e.id AND source = 'subscription'))),
		i.duration_ms, i.diff_path, i.details, r.image, t.title, t.body, t.base_commit,
		(SELECT json_group_array(json_array(name, type, sha256) ORDER BY id) FROM task_images WHERE task_id = t.id)
		FROM replay_items i JOIN tasks t ON t.id = i.task_id JOIN replays r ON r.id = i.replay_id
		WHERE i.replay_id = ? ORDER BY i.source_task_id`, replayID)
	if err != nil {
		return nil, fmt.Errorf("list replay items: %w", err)
	}
	defer rows.Close()

	var out []ReplayItem

	for rows.Next() {
		var (
			i       ReplayItem
			missing int
			ms      int64
			details string
			image   string
		)

		if err := rows.Scan(&i.ReplayID, &i.SourceTaskID, &i.TaskID, &i.Verify, &i.Stop, &i.Asked,
			&i.Turns, &i.Tokens, &i.CostEstimateUSD, &missing, &ms, &i.DiffPath, &details, &image,
			&i.Inputs.Title, &i.Inputs.Body, &i.Inputs.BaseCommit, &i.Inputs.Images); err != nil {
			return nil, fmt.Errorf("list replay items: %w", err)
		}

		if err := json.Unmarshal([]byte(details), &i.ReplayDetails); err != nil {
			return nil, fmt.Errorf("decode replay item %d: %w", i.TaskID, err)
		}

		// Older rows have only the shadow's results and usage to go by.
		i.CostMissingSessions = max(i.CostMissingSessions, missing)
		if i.Image == "" {
			i.Image = image
		}

		i.Duration = time.Duration(ms) * time.Millisecond
		out = append(out, i)
	}

	return out, rows.Err()
}

// PreviousReplay returns the newest ended replay with an id below before, so a
// cut-off replay is never a comparison base; false when none.
func (s *Store) PreviousReplay(ctx context.Context, before int64) (Replay, bool, error) {
	var (
		r       Replay
		config  string
		started int64
		ended   int64
	)

	err := s.db.QueryRowContext(ctx, `SELECT id, name, config, image, started_at, ended_at FROM replays
		WHERE id < ? AND ended_at IS NOT NULL ORDER BY id DESC LIMIT 1`, before).Scan(&r.ID, &r.Name, &config, &r.Image, &started, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return Replay{}, false, nil
	}

	if err != nil {
		return Replay{}, false, fmt.Errorf("previous replay: %w", err)
	}

	if err := json.Unmarshal([]byte(config), &r.Config); err != nil {
		return Replay{}, false, fmt.Errorf("decode replay %d: %w", r.ID, err)
	}

	r.StartedAt = time.UnixMilli(started)
	endedAt := time.UnixMilli(ended)
	r.EndedAt = &endedAt

	return r, true, nil
}
