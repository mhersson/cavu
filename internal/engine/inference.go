package engine

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"regexp"
	"slices"

	"github.com/mhersson/cavu/internal/store"
)

var (
	ErrInferenceLimit  = errors.New("the action has used all its model requests")
	ErrInferenceStale  = errors.New("the model request no longer belongs to a live action")
	ErrInferencePaused = errors.New("another task has paused this connection")
)

// InferenceClaim binds requests to one action, even when several actions
// resume the same session. Connection is the opaque registration reference.
type InferenceClaim struct {
	ID         string `json:"id"`
	TaskID     int64  `json:"task_id"`
	RunID      int64  `json:"run_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	Connection string `json:"connection"`
	Model      string `json:"model"`
	Limit      int    `json:"limit"`
	Screen     bool   `json:"screen,omitempty"`
}

func (c *RunConfig) claimInference(f Facts, role, sessionID string) {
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

	c.ThreadID = f.threads[sessionID]
	if q := f.pending; q != nil && q.claim.SessionID == sessionID {
		c.MessageID, c.Recover, c.RecoverAdmitted = q.claim.MessageID, true, q.admitted
		c.RecoverReplacement = q.replaced
	} else {
		c.MessageID = NewSessionID()
	}

	if role != RoleReview {
		c.PriorAnswers = f.Answers
	}

	c.Claim = InferenceClaim{
		ID: rand.Text(), TaskID: c.TaskID, RunID: c.RunID,
		SessionID: sessionID, MessageID: c.MessageID,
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

var threadIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

// BindThread saves a newly allocated thread before its first turn. A nonempty
// prior must name a confirmed missing thread that this action was to resume.
func (l *Loop) BindThread(ctx context.Context, claim InferenceClaim, prior, threadID string) error {
	if claim.Screen || !threadIDPattern.MatchString(threadID) {
		return ErrInferenceStale
	}

	return l.recordInference(ctx, claim, 0, &ThreadBoundPayload{
		ClaimID: claim.ID, Harness: HarnessCodex, SessionID: claim.SessionID, ThreadID: threadID, Missing: prior,
	})
}

// ReserveInference commits the charge before the controller releases a token.
func (l *Loop) ReserveInference(ctx context.Context, claim InferenceClaim, sequence int) error {
	if sequence <= 0 {
		return ErrInferenceStale
	}

	return l.recordInference(ctx, claim, sequence, nil)
}

// A conflicting cancel, claim, binding or reservation forces a fresh decision.
func (l *Loop) recordInference(ctx context.Context, claim InferenceClaim, sequence int, binding *ThreadBoundPayload) error {
	if claim.ID == "" || claim.TaskID <= 0 || claim.Model == "" || claim.Connection == "" ||
		claim.Screen != (claim.RunID == 0) || claim.Screen && claim.Limit != 1 ||
		claim.Screen != (claim.SessionID == "") || claim.Screen != (claim.MessageID == "") {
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

		if err := claim.check(events, sequence, binding); err != nil {
			return err
		}

		if err := l.checkConnection(ctx, HarnessCodex, claim.Connection); err != nil {
			return errors.Join(ErrInferenceStale, err)
		}

		// A peer may have paused the connection since this session started.
		if binding == nil && l.Paused != nil {
			sel := &Selection{Harness: HarnessCodex, Mode: "subscription", Connection: claim.Connection}
			if pause := l.Paused(claim.TaskID, sel); pause.EndpointTask != 0 || pause.limited(l.Now()) {
				return ErrInferencePaused
			}
		}

		event := store.Event{RunID: claim.RunID, At: l.Now(), Actor: actorEngine, Type: TurnReserved}
		if binding == nil {
			event.Payload, err = json.Marshal(TurnReservedPayload{ClaimID: claim.ID, Sequence: sequence})
		} else {
			p, passErr := l.newPass(ctx, claim.TaskID)
			if passErr != nil {
				return passErr
			}

			event.Type = ThreadBound

			event.Payload, err = p.encode(binding)
			if err == nil && decode[ThreadBoundPayload](event.Payload) != *binding {
				return errors.Join(ErrInferenceStale, errors.New("a secret overlaps the session binding"))
			}
		}

		if err != nil {
			return err
		}

		if _, err := l.Store.Append(ctx, claim.TaskID, last, []store.Event{event}, nil); !errors.Is(err, store.ErrConflict) {
			return err
		}
	}

	return ErrConflictCap
}

func (c InferenceClaim) check(events []store.Event, sequence int, binding *ThreadBoundPayload) error {
	used := 0

	for _, e := range slices.Backward(events) {
		if !c.Screen && e.Type == PRObserved && e.Actor == actorRunner && decode[Observation](e.Payload).State == PROpen {
			continue
		}

		if e.RunID != c.RunID || e.Actor != actorEngine {
			return ErrInferenceStale
		}

		switch e.Type {
		case ThreadBound:
			p := decode[ThreadBoundPayload](e.Payload)
			if c.Screen || binding != nil || p.ClaimID != c.ID || p.SessionID != c.SessionID || p.Harness != HarnessCodex {
				return ErrInferenceStale
			}
		case TurnReserved:
			p := decode[TurnReservedPayload](e.Payload)
			if binding != nil || p.ClaimID != c.ID || p.Sequence == sequence {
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

			if binding == nil && sequence != used+1 {
				return ErrInferenceStale
			}

			if c.Screen {
				return nil
			}

			return c.checkThread(Reduce(events), binding)
		default:
			return ErrInferenceStale
		}
	}

	return ErrInferenceStale
}

func (c InferenceClaim) checkThread(f Facts, binding *ThreadBoundPayload) error {
	if f.pending == nil || f.pending.claim != c || f.LastRun != c.RunID || !f.RunOpen || f.Cancelled || f.Merged {
		return ErrInferenceStale
	}

	current := f.threads[c.SessionID]
	if binding == nil {
		if current == "" {
			return ErrInferenceStale
		}

		return nil
	}

	if f.pending.admitted || f.pending.replaced || f.pending.request.RequireThread || current != binding.Missing {
		return ErrInferenceStale
	}

	for _, id := range f.threads {
		if id == binding.ThreadID {
			return ErrInferenceStale
		}
	}

	return nil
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
