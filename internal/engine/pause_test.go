package engine_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readsStore records the task of each EventsOmitting call.
type readsStore struct {
	engine.Store

	reads     []int64
	lastReads []int64
}

func (s *readsStore) LastEventID(ctx context.Context, taskID int64) (int64, error) {
	s.lastReads = append(s.lastReads, taskID)

	return s.Store.LastEventID(ctx, taskID)
}

func (s *readsStore) EventsOmitting(ctx context.Context, taskID int64, omit ...string) ([]store.Event, error) {
	s.reads = append(s.reads, taskID)

	return s.Store.EventsOmitting(ctx, taskID, omit...)
}

// stopTask records a stop on the task as the engine would.
func (h *harness) stopTask(id int64, p engine.StoppedPayload) {
	h.t.Helper()

	raw, err := json.Marshal(p)
	require.NoError(h.t, err)

	_, err = h.store.Append(h.t.Context(), id, -1, []store.Event{{Type: engine.Stopped, Actor: "engine", Payload: raw}}, nil)
	require.NoError(h.t, err)
}

func TestPausesFollowTheStore(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	endpoint, limited, alsoLimited := h.started(), h.started(), h.started()
	resets := now.Add(time.Hour)

	h.stopTask(endpoint.ID, engine.StoppedPayload{Reason: engine.StopEndpoint, Action: engine.ClearRetry})
	h.stopTask(alsoLimited.ID, engine.StoppedPayload{Reason: engine.StopUsageLimit, Action: engine.ClearNone, ResetsAt: resets})
	h.stopTask(limited.ID, engine.StoppedPayload{Reason: engine.StopUsageLimit, Action: engine.ClearNone, ResetsAt: resets})

	s := &readsStore{Store: h.store}

	var p engine.Pauses

	require.NoError(t, p.Read(ctx, s))
	assert.ElementsMatch(t, []int64{h.task.ID, endpoint.ID, limited.ID, alsoLimited.ID}, s.reads, "the first read reads every task")

	got := p.Of(h.task.ID, nil)
	assert.Equal(t, endpoint.ID, got.EndpointTask)
	assert.True(t, resets.Equal(got.LimitedUntil), got.LimitedUntil)
	assert.Equal(t, limited.ID, got.LimitedBy, "of two limits that reset together, the lower task names the pause")
	assert.Zero(t, p.Of(endpoint.ID, nil).EndpointTask, "a task's own stop does not pause it")
	assert.Equal(t, alsoLimited.ID, p.Of(limited.ID, nil).LimitedBy, "a task's own stop does not pause it")

	s.reads = nil
	require.NoError(t, p.Read(ctx, s))
	assert.Empty(t, s.reads, "a task with no new event is not read again")

	require.NoError(t, h.loop.Retry(ctx, endpoint.ID))
	require.NoError(t, p.Read(ctx, s))
	assert.Equal(t, []int64{endpoint.ID}, s.reads, "only the task with a new event is read")
	assert.Zero(t, p.Of(h.task.ID, nil).EndpointTask, "a retry lifts the pause")
}

func TestPausesFollowTheSessionAccount(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	from := &engine.Selection{Harness: engine.HarnessCodex, Mode: "subscription", Connection: "account-A"}
	h.addTo(h.task.ID, now, engine.RunStarted, engine.RunStartedPayload{Reason: "initial", Selection: from})
	h.stopTask(h.task.ID, engine.StoppedPayload{Reason: engine.StopUsageLimit, ResetsAt: now.Add(time.Hour)})

	var p engine.Pauses
	require.NoError(t, p.Read(ctx, h.store))
	assert.Equal(t, h.task.ID, p.Of(100, from).LimitedBy)
	assert.Zero(t, p.Of(100, &engine.Selection{Harness: engine.HarnessClaudeCode, Mode: "subscription"}))
	assert.Zero(t, p.Of(100, &engine.Selection{Harness: engine.HarnessCodex, Mode: "subscription", Connection: "account-B"}))
}

func TestUpgradeScopesAnOpenPauseToTheOldMode(t *testing.T) {
	h := newHarness(t)
	h.keyMode()
	h.seed(ev(engine.RunStarted, `{"reason":"initial"}`))
	h.stopTask(h.task.ID, engine.StoppedPayload{Reason: engine.StopEndpoint, Action: engine.ClearRetry})
	h.upgradeSelection()
	h.set("endpoint_mode", "subscription")

	var p engine.Pauses
	require.NoError(t, p.Read(t.Context(), h.store))
	assert.Equal(t, h.task.ID, p.Of(100, &engine.Selection{Harness: engine.HarnessClaudeCode, Mode: "key"}).EndpointTask)
	assert.Zero(t, p.Of(100, &engine.Selection{Harness: engine.HarnessClaudeCode, Mode: "subscription"}))
}

func TestLegacyPauseWithoutModeHoldsOnlyClaude(t *testing.T) {
	h := newHarness(t)
	h.set("endpoint_mode", "")
	h.seed(ev(engine.RunStarted, `{"reason":"initial"}`))
	h.stopTask(h.task.ID, engine.StoppedPayload{Reason: engine.StopEndpoint, Action: engine.ClearRetry})
	h.upgradeSelection()

	var p engine.Pauses
	require.NoError(t, p.Read(t.Context(), h.store))

	for _, mode := range []string{"key", "subscription"} {
		assert.Equal(t, h.task.ID, p.Of(100, &engine.Selection{Harness: engine.HarnessClaudeCode, Mode: mode}).EndpointTask)
	}

	assert.Zero(t, p.Of(100, &engine.Selection{Harness: engine.HarnessCodex, Mode: "subscription"}))
}
