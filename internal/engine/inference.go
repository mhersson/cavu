package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"

	"github.com/mhersson/cavu/internal/store"
)

var (
	ErrInferenceLimit = errors.New("the action has used all its model requests")
	ErrInferenceStale = errors.New("the model request no longer belongs to a live action")
)

// InferenceClaim binds requests to one action, even when several actions
// resume the same session. Connection is the opaque registration reference.
type InferenceClaim struct {
	ID         string `json:"id"`
	TaskID     int64  `json:"task_id"`
	RunID      int64  `json:"run_id,omitempty"`
	Connection string `json:"connection"`
	Model      string `json:"model"`
	Limit      int    `json:"limit"`
	Screen     bool   `json:"screen,omitempty"`
}

func (c *RunConfig) claimInference(role string) {
	if c.Harness != HarnessCodex {
		return
	}

	model := c.Agent.Model

	switch role {
	case RoleStrong:
		model = c.Agent.Strong.Model
	case RoleReview:
		model = c.Agent.Review.Model
	}

	c.Claim = InferenceClaim{
		ID: rand.Text(), TaskID: c.TaskID, RunID: c.RunID,
		Connection: c.Connection, Model: model, Limit: c.Agent.MaxTurns,
	}
}

func (c *ScreenConfig) claimInference(taskID int64) {
	if c.Harness == HarnessCodex {
		c.Claim = InferenceClaim{
			ID: rand.Text(), TaskID: taskID, Screen: true,
			Connection: c.Connection, Model: c.Agent.Model, Limit: 1,
		}
	}
}

// ReserveInference commits the charge before the controller releases a token.
// A conflicting cancel, claim or reservation forces a fresh decision.
func (l *Loop) ReserveInference(ctx context.Context, claim InferenceClaim, sequence int) error {
	if claim.ID == "" || claim.TaskID <= 0 || claim.Model == "" || claim.Connection == "" || sequence <= 0 ||
		claim.Screen != (claim.RunID == 0) || claim.Screen && claim.Limit != 1 {
		return ErrInferenceStale
	}

	for range maxConflicts {
		last, err := l.Store.LastEventID(ctx, claim.TaskID)
		if err != nil {
			return err
		}

		events, err := l.Store.EventsOmitting(ctx, claim.TaskID, ProgressTypes...)
		if err != nil {
			return err
		}

		if err := claim.check(events, sequence); err != nil {
			return err
		}

		if err := l.checkConnection(ctx, HarnessCodex, claim.Connection); err != nil {
			return errors.Join(ErrInferenceStale, err)
		}

		// Only the engine-generated id that matched the recorded claim and
		// the numeric sequence enter the reservation.
		raw, err := json.Marshal(TurnReservedPayload{ClaimID: claim.ID, Sequence: sequence})
		if err != nil {
			return err
		}

		event := store.Event{RunID: claim.RunID, At: l.Now(), Actor: actorEngine, Type: TurnReserved, Payload: raw}
		if _, err := l.Store.Append(ctx, claim.TaskID, last, []store.Event{event}, nil); !errors.Is(err, store.ErrConflict) {
			return err
		}
	}

	return ErrConflictCap
}

func (c InferenceClaim) check(events []store.Event, sequence int) error {
	used := 0

	for _, e := range slices.Backward(events) {
		if !c.Screen && e.Type == PRObserved && e.Actor == actorRunner && decode[Observation](e.Payload).State == PROpen {
			continue
		}

		if e.RunID != c.RunID || e.Actor != actorEngine {
			return ErrInferenceStale
		}

		switch e.Type {
		case TurnReserved:
			p := decode[TurnReservedPayload](e.Payload)
			if p.ClaimID != c.ID || p.Sequence == sequence {
				return ErrInferenceStale
			}

			used++
		case SessionStarted, ReviewStarted, ScreenStarted:
			saved := decode[struct{ Claim InferenceClaim }](e.Payload).Claim
			if saved != c || c.Screen != (e.Type == ScreenStarted) {
				return ErrInferenceStale
			}

			if used >= c.Limit {
				return ErrInferenceLimit
			}

			if sequence != used+1 {
				return ErrInferenceStale
			}

			return nil
		default:
			return ErrInferenceStale
		}
	}

	return ErrInferenceStale
}

// The driver can only report its own turns. End and cut events show the
// same admissions that are already charged, including after cancellation.
func (l *Loop) reconcileTurns(ctx context.Context, claim InferenceClaim, turns *int) error {
	if claim.ID == "" {
		return nil
	}

	ctx, cancel := recording(ctx)
	defer cancel()

	events, err := l.Store.EventsOmitting(ctx, claim.TaskID, ProgressTypes...)
	if err != nil {
		return err
	}

	count := 0

	for _, e := range events {
		if e.Type == TurnReserved && decode[TurnReservedPayload](e.Payload).ClaimID == claim.ID {
			count++
		}
	}

	*turns = count

	return nil
}
