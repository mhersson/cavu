package engine

import (
	"context"
	"fmt"
)

type pausedTask struct {
	StopFact
	selection *Selection
}

// Untagged stops predate harness selection and can only belong to Claude.
func (p pausedTask) applies(to *Selection) bool {
	if p.selection == nil || p.selection.Harness == HarnessClaudeCode && p.selection.Mode == "" {
		return to == nil || to.Harness == HarnessClaudeCode
	}

	if to == nil {
		return p.selection.Harness == HarnessClaudeCode
	}

	return p.selection.Harness == to.Harness && p.selection.Mode == to.Mode && p.selection.Connection == to.Connection
}

// Pauses holds every task's open stop as the store last showed it, so a reader
// outside a scheduler gives Decide the pauses a scheduler would. The zero value is ready.
type Pauses struct {
	last  map[int64]int64 // a task's newest event id when its stop was read
	stops map[int64]pausedTask
}

// Read re-reads the open stop of each task whose newest event changed since the last Read.
func (p *Pauses) Read(ctx context.Context, s Store) error {
	ids, err := s.LastEventIDs(ctx)
	if err != nil {
		return err
	}

	if p.last == nil {
		p.last, p.stops = map[int64]int64{}, map[int64]pausedTask{}
	}

	for id, last := range ids {
		if p.last[id] == last {
			continue
		}

		events, err := s.EventsOmitting(ctx, id, ProgressTypes...)
		if err != nil {
			return fmt.Errorf("task %d: %w", id, err)
		}

		f := Reduce(events)
		if st := f.OpenStop; st != nil {
			selection := f.Selection
			if selection == nil && f.LastRun != 0 && (st.Reason == StopEndpoint || st.Reason == StopUsageLimit) {
				old, err := s.LegacyAgentSettings(ctx)
				if err != nil {
					return err
				}

				selection = &Selection{Harness: HarnessClaudeCode, Mode: old["endpoint_mode"]}
			}

			p.stops[id] = pausedTask{*st, selection}
		} else {
			delete(p.stops, id)
		}

		p.last[id] = last
	}

	return nil
}

// Of is what the other tasks' open stops mean for taskID; it fits Loop.Paused.
func (p *Pauses) Of(taskID int64, selection *Selection) Pause {
	return pauseOf(p.stops, taskID, selection)
}

// pauseOf is what the open stops of tasks other than taskID mean for it: the
// lowest task with an endpoint stop, and the latest usage-limit reset with the
// lowest task that holds it, since one account's limits reset together.
func pauseOf(stops map[int64]pausedTask, taskID int64, selection *Selection) Pause {
	var p Pause

	for id, st := range stops {
		switch {
		case id == taskID || !st.applies(selection):
		case st.Reason == StopEndpoint && (p.EndpointTask == 0 || id < p.EndpointTask):
			p.EndpointTask = id
		case st.Reason == StopUsageLimit && (st.ResetsAt.After(p.LimitedUntil) || st.ResetsAt.Equal(p.LimitedUntil) && id < p.LimitedBy):
			p.LimitedUntil, p.LimitedBy = st.ResetsAt, id
		}
	}

	return p
}
