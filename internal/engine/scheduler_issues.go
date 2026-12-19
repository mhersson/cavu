package engine

import (
	"context"
	"errors"
	"time"
)

// issueLook is the wait between two looks for a project's new issues, after
// one that answered; after a failed one the wait is a pull request's look's.
const issueLook = time.Minute

// issueLook is how a look for a project's new issues ended.
type issueList struct {
	project int64
	at      time.Time // when the pass started it
	err     error
}

// screenEnd is how a screen ended.
type screenEnd struct {
	task int64
	err  error
}

// screenSeen is an imported task as the screen lane last read it: its newest
// event id then, and when it is read again without an event, the zero time
// for never.
type screenSeen struct {
	last int64
	due  time.Time
	wait time.Duration // after a screen that failed, the wait before due
}

// lookForIssues starts a look for the new issues of each project that imports
// them whose look is due, off the pass's goroutine and in no slot. A project
// whose import is turned on is looked at in the pass that finds it.
func (s *Scheduler) lookForIssues(ctx context.Context, r *round, now time.Time) {
	ps, err := s.Loop.Store.Projects(ctx)
	if err != nil {
		s.report(ctx, 0, err)

		return
	}

	for _, p := range ps {
		c := r.issues[p.ID]

		switch {
		case p.Issues.Since == nil && (c == nil || !c.looking):
			delete(r.issues, p.ID)

			continue
		case p.Issues.Since == nil:
			continue
		case c == nil:
			c = &poll{}
			r.issues[p.ID] = c
		}

		if c.looking || now.Before(c.next) {
			continue
		}

		c.looking = true
		listed, id := r.listed, p.ID

		go func() {
			_, err := s.Loop.ImportIssues(ctx, id)
			listed <- issueList{project: id, at: now, err: err}
		}()
	}
}

// listedIssues sets the project's next look by how its last one ended: a
// minute after one that answered, after a failure as a pull request's look
// backs off. A run of failures is reported once.
func (s *Scheduler) listedIssues(ctx context.Context, r *round, l issueList) {
	c := r.issues[l.project]
	c.looking = false

	if l.err == nil {
		c.backoff, c.failed = 0, nil
		c.next = l.at.Add(issueLook)

		return
	}

	if c.failed == nil {
		s.report(ctx, 0, l.err)
	}

	c.failed = l.err
	c.backoff = min(max(2*c.backoff, firstBackoff), maxBackoff)
	wait := c.backoff

	if limited, ok := errors.AsType[*RateLimited](l.err); ok {
		wait = min(max(wait, limited.Until.Sub(l.at)), maxRateWait)
	}

	c.next = l.at.Add(wait)
}

// screenNext starts the screen of the oldest imported task whose screen is
// due, off the pass's goroutine and in the check's lane. A task is read again
// only after an event of its own or when its clock comes due; one whose issue
// has a verdict is never read here again.
func (s *Scheduler) screenNext(ctx context.Context, r *round, ids map[int64]int64, now time.Time) {
	imports, err := s.Loop.Store.Imports(ctx)
	if err != nil {
		s.report(ctx, 0, err)

		return
	}

	for _, im := range imports {
		id := im.TaskID

		if seen, ok := r.screens[id]; ok && seen.last == ids[id] && (seen.due.IsZero() || now.Before(seen.due)) {
			continue
		}

		snap, err := s.Loop.Snapshot(ctx, id)
		if err != nil {
			s.report(ctx, id, err)
			r.screens[id] = screenSeen{last: ids[id], due: now.Add(firstReread)}

			continue
		}

		if ScreenDue(snap.Facts, now) {
			r.screening = id
			screened := r.screened

			go func() { screened <- screenEnd{task: id, err: s.Loop.Screen(ctx, id)} }()

			return
		}

		seen := screenSeen{last: snap.LastEventID}
		if !ScreenSettled(snap.Facts) {
			if at, ok := snap.Facts.screenDueAt(); ok {
				seen.due = at
			}
		}

		r.screens[id] = seen
	}
}

// screenEnded frees the lane and reads the task again a little later, when
// the screen's events have settled, or after a failure as a task whose read
// failed is, so a screen that cannot run now does not run at every pass.
func (s *Scheduler) screenEnded(ctx context.Context, r *round, e screenEnd) {
	r.screening = 0
	now := s.Loop.Now()
	seen := r.screens[e.task]
	seen.wait = 0

	if e.err != nil {
		s.report(ctx, e.task, e.err)
		seen.wait = min(max(2*r.screens[e.task].wait, firstReread), maxReread)
	}

	last, err := s.Loop.Store.LastEventID(ctx, e.task)
	if err != nil {
		s.report(ctx, e.task, err)
	}

	seen.last, seen.due = last, now.Add(max(seen.wait, firstReread))
	r.screens[e.task] = seen
}
