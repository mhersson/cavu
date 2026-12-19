package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mhersson/cavu/internal/store"
)

// WaitingForSlot is why a task that would act does not, while every slot is taken.
const WaitingForSlot = "Waiting for a free slot."

// The poller's clock: the next look at a watched task's pull request comes
// fastLook after a look that answered fast, else slowLook; after a failed look
// firstBackoff, doubled for each failure in a row up to maxBackoff; under a
// rate limit at the later of that and when it lifts, at most maxRateWait away.
const (
	fastLook     = 10 * time.Second
	slowLook     = time.Minute
	firstBackoff = 10 * time.Second
	maxBackoff   = 5 * time.Minute
	maxRateWait  = time.Hour
)

// The clock of a task whose drive or read failed: it is read again firstReread
// after the failure, doubled for each failure in a row up to maxReread, until an
// event comes or the task rests or is watched.
const (
	firstReread = time.Minute
	maxReread   = 30 * time.Minute
)

// Scheduler drives every task that can act, at most the concurrency setting at
// a time, starts each started batch's tasks one after another, and runs
// requested environment checks one at a time, each in a slot. With Issues it
// also looks for each importing project's new issues on a clock of its own and
// screens the issues it took in one at a time, in the lane of the checks and
// only in a slot no started task waits for.
// It looks at the pull request of each task Decide watches on a clock of its
// own, unless NoLooks, and reads a task whose drive or read failed again on another; neither
// decides anything, and both are kept in memory only, as is the check it runs.
// What else it keeps is a cache of the store, so a new Scheduler carries on
// where an old one stopped.
type Scheduler struct {
	Loop    *Loop
	Tick    time.Duration                 // 0 means 2 seconds
	Only    func(store.Task) bool         // nil: every task
	Checks  bool                          // also run requested environment checks
	NoLooks bool                          // look at no pull request Decide watches; the look before a publish is the publish's own
	Issues  bool                          // also take in the new issues of each project that imports them, and screen them
	OnError func(taskID int64, err error) // an error met, not the end of ctx; taskID 0 when no task's; nil drops it

	once    sync.Once
	nudge   chan struct{}
	passed  func()       // a test's hook, called at the end of each pass
	driving atomic.Int64 // drives in flight

	mu       sync.Mutex
	waiting  map[int64]string     // why a task does not act
	stops    map[int64]pausedTask // a task's open stop, as the newest pass to read the task saw it
	checkRun runningCheck
}

// runningCheck is the environment check a scheduler runs, if any.
type runningCheck struct {
	project int64 // 0 when no check runs
	since   time.Time
}

// round is what one Run keeps. Only Run's goroutine touches it.
type round struct {
	drives   map[int64]*flight
	polls    map[int64]*poll  // each watched task's clock, kept until it rests or a read or drive of it fails: a stop between two looks keeps a rate limit's wait
	rereads  map[int64]reread // the clock of each task whose newest drive or read failed
	seen     map[int64]int64  // a task's newest event id when it was found with nothing to drive
	loose    map[int64]bool   // tasks whose last drive may have left containers up
	checking bool
	ends     chan end
	looks    chan look
	checked  chan error

	issues    map[int64]*poll      // each importing project's clock of looks for new issues
	screens   map[int64]screenSeen // an imported task's newest event id when it had no screen due, and when one comes due
	screening int64                // the task whose screen runs, 0 for none
	listed    chan issueList
	screened  chan screenEnd
}

// flight is a drive in progress.
type flight struct {
	cancel  context.CancelFunc
	checked int64 // the newest event id read for a person's cancel
	slot    bool  // the drive's action starts a container
}

// poll is the poller's clock of a watched task.
type poll struct {
	until   time.Time     // the watch's Until, when a clock rule of Decide's may end it
	next    time.Time     // when the next look is due
	backoff time.Duration // the wait after the newest look's failure, 0 after a success
	failed  error         // the newest look's error, nil after a success
	looking bool          // a look is in flight
}

// due is when the watched task is read again without an event.
func (p *poll) due() time.Time {
	if !p.until.IsZero() && p.until.Before(p.next) {
		return p.until
	}

	return p.next
}

// reread is the clock of a task whose drive or read failed.
type reread struct {
	next time.Time     // when the task is read again without an event
	wait time.Duration // the wait before next
}

// failed has the task read again after an event or when its clock comes due,
// not at every pass, where a failing clean would repeat at each.
func (r *round) failed(id, last int64, now time.Time) {
	r.seen[id] = last
	delete(r.polls, id)

	f := r.rereads[id]
	f.wait = min(max(2*f.wait, firstReread), maxReread)
	f.next = now.Add(f.wait)
	r.rereads[id] = f
}

// look is how a look at a task's pull request ended.
type look struct {
	id   int64
	at   time.Time // when the pass started it
	fast bool
	err  error
}

// end is how a drive ended.
type end struct {
	id, last int64 // last: the task's newest event id when the drive failed
	err      error
	cut      bool // the drive's context ended first
}

// Run decides and drives until ctx ends. It then interrupts what is in flight,
// releases each open run it drove, keeping its volumes, and returns nil.
func (s *Scheduler) Run(ctx context.Context) error {
	ticker := time.NewTicker(cmp.Or(s.Tick, 2*time.Second))
	defer ticker.Stop()

	s.mu.Lock()
	s.waiting, s.stops = map[int64]string{}, map[int64]pausedTask{}
	s.mu.Unlock()

	s.Loop.Paused = s.Paused
	r := &round{
		drives: map[int64]*flight{}, polls: map[int64]*poll{}, rereads: map[int64]reread{}, seen: map[int64]int64{}, loose: map[int64]bool{},
		ends: make(chan end), looks: make(chan look), checked: make(chan error, 1),
		issues: map[int64]*poll{}, screens: map[int64]screenSeen{}, listed: make(chan issueList), screened: make(chan screenEnd, 1),
	}
	nudge := s.nudges()

	for ctx.Err() == nil {
		s.pass(ctx, r)

		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-nudge:
		case e := <-r.ends:
			s.ended(ctx, r, e)
		case l := <-r.looks:
			s.looked(ctx, r, l)
		case err := <-r.checked:
			r.checking = false

			s.report(ctx, 0, err)
		case l := <-r.listed:
			s.listedIssues(ctx, r, l)
		case e := <-r.screened:
			s.screenEnded(ctx, r, e)
		}
	}

	for len(r.drives) > 0 {
		s.ended(ctx, r, <-r.ends)
	}

	for _, p := range r.polls {
		if p.looking {
			<-r.looks
		}
	}

	if r.checking {
		s.report(ctx, 0, <-r.checked)
	}

	for _, p := range r.issues {
		if p.looking {
			<-r.listed
		}
	}

	if r.screening != 0 {
		s.screenEnded(ctx, r, <-r.screened)
	}

	for _, id := range slices.Sorted(maps.Keys(r.loose)) {
		rctx, cancel := recording(ctx)
		s.report(rctx, id, s.Loop.ReleaseOpenRun(rctx, id))
		cancel()
	}

	return nil
}

// Nudge makes Run decide now instead of at its next tick.
func (s *Scheduler) Nudge() {
	select {
	case s.nudges() <- struct{}{}:
	default:
	}
}

func (s *Scheduler) nudges() chan struct{} {
	s.once.Do(func() { s.nudge = make(chan struct{}, 1) })

	return s.nudge
}

// Driving reports whether a drive is in flight. A task can rest before its
// drive ends, while the drive still releases the task's run.
func (s *Scheduler) Driving() bool { return s.driving.Load() > 0 }

// Waiting is why the task is not acting: a wait's or a watch's reason, the
// error of the newest look at a watched task's pull request and when the next
// comes, WaitingForSlot, or "".
func (s *Scheduler) Waiting(taskID int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.waiting[taskID]
}

// CheckStarted is when the project's environment check that runs now started,
// or the zero time. It stays set until the check has stored its result.
func (s *Scheduler) CheckStarted(projectID int64) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.checkRun.project != projectID {
		return time.Time{}
	}

	return s.checkRun.since
}

// Paused answers Loop.Paused from the open stops the scheduler's passes saw.
func (s *Scheduler) Paused(taskID int64, selection *Selection) Pause {
	s.mu.Lock()
	defer s.mu.Unlock()

	return pauseOf(s.stops, taskID, selection)
}

func (s *Scheduler) pass(ctx context.Context, r *round) {
	if s.passed != nil {
		defer s.passed()
	}

	set, err := s.Loop.Store.Settings(ctx)
	if err != nil {
		s.report(ctx, 0, err)

		return
	}

	slots, err := Concurrency(set)
	if err != nil {
		s.report(ctx, 0, err)

		return
	}

	// Before the tasks are read, so a task it starts is decided in this pass.
	s.advance(ctx, r)

	ids, err := s.Loop.Store.LastEventIDs(ctx)
	if err != nil {
		s.report(ctx, 0, err)

		return
	}

	now := s.Loop.Now()

	// Every task is read before any drive starts, so each decision, and each
	// drive's first, sees every open stop. A task Only leaves out still pauses the rest.
	var acts []Snapshot

	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if f := r.drives[id]; f != nil {
			s.cancelIfAsked(ctx, id, f, ids[id])

			continue
		}

		// A watched task, or one whose drive or read failed, is also read when its
		// clock comes due; a watched task never while a look is in flight.
		p, f := r.polls[id], r.rereads[id]
		if p != nil && p.looking || r.seen[id] == ids[id] && (p == nil || now.Before(p.due())) && (f.next.IsZero() || now.Before(f.next)) {
			continue
		}

		if r.seen[id] != ids[id] {
			delete(r.rereads, id) // an event came
		}

		snap, err := s.Loop.Snapshot(ctx, id)
		if err != nil {
			s.report(ctx, id, err)
			r.failed(id, ids[id], now)

			continue
		}

		s.mu.Lock()
		if st := snap.Facts.pause(snap.Selection); st != nil {
			s.stops[id] = *st
		} else {
			delete(s.stops, id)
		}
		s.mu.Unlock()

		if s.Only != nil && !s.Only(snap.Task) {
			r.seen[id] = snap.LastEventID
			delete(r.rereads, id)

			continue
		}

		acts = append(acts, snap)
	}

	// A requested check takes the first free slot, before any task. A screen
	// shares its lane, since both use the sandbox of run and task id 0.
	if s.Checks && !r.checking && r.screening == 0 && r.busy() < slots {
		s.check(ctx, r)
	}

	if s.Issues {
		s.lookForIssues(ctx, r, now)
	}

	// A task a person started takes a free slot before a screen of an issue
	// nobody started yet, so new issues never keep started work waiting.
	starved := false

	for _, snap := range acts {
		id := snap.Task.ID
		if snap.selectionErr == nil {
			snap.Pause = s.Paused(id, snap.Selection) // now from every stop this pass read
		}

		a := Decide(snap)
		why := ""

		switch {
		case snap.watches(a):
			why = s.watch(ctx, r, id, a, now)
			if a.Kind == KindWatch {
				r.seen[id] = snap.LastEventID
			} else {
				delete(r.seen, id) // a peer's pause can lift before the next look
			}

			delete(r.rereads, id)
		case a.Kind == KindNone:
			r.seen[id] = snap.LastEventID
			delete(r.polls, id)
			delete(r.rereads, id)
		case a.Kind == KindWait:
			why = a.Why
		case slotless(a.Kind) || r.busy() < slots:
			s.drive(ctx, r, snap, !slotless(a.Kind))
		default:
			why, starved = WaitingForSlot, true
		}

		s.mu.Lock()
		if why != "" {
			s.waiting[id] = why
		} else {
			delete(s.waiting, id)
		}
		s.mu.Unlock()
	}

	if s.Issues && !starved && !r.checking && r.screening == 0 && r.busy() < slots {
		s.screenNext(ctx, r, ids, now)
	}
}

// advance takes the next step of each started batch that has not ended, once
// per pass: a start of its current task, which takes no slot, or its settle. A
// verified task rests, read again only on an event of its own, so it is read
// once it has a step that no event of its own brings, unless a failure's clock
// holds it.
func (s *Scheduler) advance(ctx context.Context, r *round) {
	bs, err := s.Loop.Store.Batches(ctx, store.BatchFilter{Ended: new(false)})
	if err != nil {
		s.report(ctx, 0, err)

		return
	}

	for _, b := range bs {
		if b.StartedAt == nil {
			continue
		}

		read, err := s.Loop.step(ctx, b, s.Only)
		if err != nil {
			s.report(ctx, 0, fmt.Errorf("batch %d: %w", b.ID, err))
		}

		for i, id := range b.Tasks {
			if read != nil && read.wakes(i) && r.rereads[id].next.IsZero() {
				delete(r.seen, id)
			}
		}
	}
}

// slotless reports whether an action starts no container, so its drive takes no slot.
func slotless(k ActionKind) bool {
	return k == KindStop || k == KindReady || k == KindClean || k == KindDescribe
}

// busy counts the slots taken: one per drive that starts a container, one for
// a running check, and one for a running screen.
func (r *round) busy() int {
	n := 0

	for _, f := range r.drives {
		if f.slot {
			n++
		}
	}

	if r.checking {
		n++
	}

	if r.screening != 0 {
		n++
	}

	return n
}

// watch looks at the task's pull request when its next look is due, off the
// pass's goroutine and in no slot, and returns why the task waits.
func (s *Scheduler) watch(ctx context.Context, r *round, id int64, a Action, now time.Time) string {
	if s.NoLooks {
		return a.Why
	}

	p := r.polls[id]
	if p == nil {
		p = &poll{} // due at once: a new Scheduler looks in its first pass
		r.polls[id] = p
	}

	p.until = a.Until

	if !now.Before(p.next) {
		p.looking = true
		looks := r.looks

		go func() {
			fast, err := s.Loop.Observe(ctx, id)
			looks <- look{id: id, at: now, fast: fast, err: err}
		}()
	}

	if p.failed != nil {
		return fmt.Sprintf("The last look at the pull request failed: %v. The next look is at %s.", p.failed, p.next.UTC().Format(time.RFC3339))
	}

	return a.Why
}

// looked sets the task's next look by how its last one ended, and has the next
// pass read the task again. A run of failures is reported once; Waiting tells the newest.
func (s *Scheduler) looked(ctx context.Context, r *round, l look) {
	p := r.polls[l.id]
	p.looking = false

	delete(r.seen, l.id)

	if l.err == nil {
		p.backoff, p.failed = 0, nil
		p.next = l.at.Add(slowLook)

		if l.fast {
			p.next = l.at.Add(fastLook)
		}

		return
	}

	if p.failed == nil {
		s.report(ctx, l.id, l.err)
	}

	p.failed = l.err
	p.backoff = min(max(2*p.backoff, firstBackoff), maxBackoff)
	wait := p.backoff

	// A reset that is not ahead, as after a Retry-After of 0, still waits the backoff.
	if limited, ok := errors.AsType[*RateLimited](l.err); ok {
		wait = min(max(wait, limited.Until.Sub(l.at)), maxRateWait)
	}

	p.next = l.at.Add(wait)
}

// cancelIfAsked ends the drive's context once a person's cancel of its task
// is recorded, reading only the events since its last look.
func (s *Scheduler) cancelIfAsked(ctx context.Context, id int64, f *flight, last int64) {
	if last == f.checked {
		return
	}

	evs, err := s.Loop.Store.Events(ctx, id, f.checked, 0)
	if err != nil {
		s.report(ctx, id, err)

		return
	}

	for _, e := range evs {
		if e.Type == HumanCancelled {
			f.cancel()
		}

		f.checked = e.ID
	}
}

func (s *Scheduler) drive(ctx context.Context, r *round, snap Snapshot, slot bool) {
	id := snap.Task.ID
	dctx, cancel := context.WithCancel(ctx)
	r.drives[id] = &flight{cancel: cancel, checked: snap.LastEventID, slot: slot}
	r.loose[id] = true
	ends := r.ends

	s.driving.Add(1)

	go func() {
		defer cancel()

		_, err := s.Loop.RunTask(dctx, id)
		e := end{id: id, err: err, cut: dctx.Err() != nil}

		if err != nil && !e.cut {
			var lerr error

			e.last, lerr = s.Loop.Store.LastEventID(dctx, id)
			e.err = errors.Join(err, lerr)
		}

		ends <- e
	}()
}

func (s *Scheduler) ended(ctx context.Context, r *round, e end) {
	delete(r.drives, e.id)
	s.driving.Add(-1)

	switch {
	case e.cut: // the next pass, or the end of Run, takes the task up
	case e.err != nil:
		s.report(ctx, e.id, e.err)
		r.failed(e.id, e.last, s.Loop.Now())
	default:
		delete(r.loose, e.id) // a drive that rests or waits has released its run
	}
}

// check runs the oldest requested environment check in a slot.
func (s *Scheduler) check(ctx context.Context, r *round) {
	ps, err := s.Loop.Store.Projects(ctx)
	if err != nil {
		s.report(ctx, 0, err)

		return
	}

	var next *store.Project

	for i, p := range ps {
		if p.CheckRequestedAt != nil && (next == nil || p.CheckRequestedAt.Before(*next.CheckRequestedAt)) {
			next = &ps[i]
		}
	}

	if next == nil {
		return
	}

	r.checking = true
	checked := r.checked

	s.mu.Lock()
	s.checkRun = runningCheck{project: next.ID, since: s.Loop.Now()}
	s.mu.Unlock()

	// CheckProject's two halves, so only a failure to store is reported: the
	// check's own error is the fault it stores.
	go func() {
		started, res, suggestion, err := s.Loop.checkEnvironment(ctx, next.ID)
		err = s.Loop.storeCheck(ctx, started, *next.CheckRequestedAt, res, suggestion, err)

		// Cleared after the store, so a reader always sees the check or its result.
		s.mu.Lock()
		s.checkRun = runningCheck{}
		s.mu.Unlock()

		if errors.Is(err, errChangedDuringCheck) {
			err = nil // the request stays, so the next pass checks again
		}

		checked <- err
	}()
}

// report passes err to OnError unless err is nil or ctx has ended.
func (s *Scheduler) report(ctx context.Context, taskID int64, err error) {
	if err != nil && ctx.Err() == nil && s.OnError != nil {
		s.OnError(taskID, err)
	}
}
