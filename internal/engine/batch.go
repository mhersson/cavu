package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mhersson/cavu/internal/store"
)

// MaxBatchTasks is the most tasks a batch holds.
const MaxBatchTasks = 50

// BatchEdit is what a person changes of a batch: a nil field keeps what is
// there, and Tasks is the whole list in order.
type BatchEdit struct {
	Name  *string
	Tasks *[]int64
}

// CreateBatch makes a batch called name of the project's tasks, in order, a
// draft or with start started in the same write. Only free drafts join: a
// task of the project that has not started, is in no batch and depends on no
// task. Each gets an event that it joined, in the write that makes the batch,
// which a start of it in between makes lose. A start the project cannot take
// is refused before anything is written.
func (l *Loop) CreateBatch(ctx context.Context, projectID int64, name string, tasks []int64, start bool) (store.Batch, error) {
	if err := checkLine("name", name); err != nil {
		return store.Batch{}, err
	}

	if len(tasks) == 0 {
		return store.Batch{}, refuse("a batch needs a task")
	}

	if err := checkList(tasks); err != nil {
		return store.Batch{}, err
	}

	pr, err := l.Store.Project(ctx, projectID)
	if err != nil {
		return store.Batch{}, fmt.Errorf("project %d: %w", projectID, err)
	}

	if pr.RemovedAt != nil {
		return store.Batch{}, refuse("project %q has been removed", pr.Name)
	}

	if start {
		if err := publishes(pr); err != nil {
			return store.Batch{}, err
		}
	}

	p, err := l.newPass(ctx, 0)
	if err != nil {
		return store.Batch{}, err
	}

	var b store.Batch

	for range maxConflicts {
		appends := make([]store.TaskAppend, len(tasks))

		for i, id := range tasks {
			if appends[i], err = l.join(ctx, p, projectID, 0, name, id); err != nil {
				return store.Batch{}, err
			}
		}

		// The time as the store keeps it, so the batch given back is the one read later.
		created := time.UnixMilli(l.Now().UnixMilli())

		row := store.Batch{ProjectID: projectID, Name: name, Tasks: tasks, CreatedAt: created}
		if start {
			row.StartedAt = &created
		}

		b, err = l.Store.CreateBatch(ctx, row, appends)
		if !errors.Is(err, store.ErrConflict) {
			break
		}
	}

	if err != nil {
		return store.Batch{}, fmt.Errorf("create batch: %w", err)
	}

	return b, nil
}

// EditBatch renames the batch or gives it a new list of tasks, from the
// version the caller read: another version is store.ErrConflict. The name is
// fixed from the start. A task that has started keeps its place; the others
// may be moved or taken out, and free drafts join, but a started batch keeps
// a task to verify and a complete one takes no change to its list.
func (l *Loop) EditBatch(ctx context.Context, id, version int64, e BatchEdit) error {
	if e.Name != nil {
		if err := checkLine("name", *e.Name); err != nil {
			return err
		}
	}

	if e.Tasks != nil {
		if err := checkList(*e.Tasks); err != nil {
			return err
		}
	}

	return l.writeBatch(ctx, id, version, func(p *pass, b store.Batch) (store.BatchWrite, error) {
		w := store.BatchWrite{Version: b.Version, Name: e.Name}

		switch {
		case b.EndedAt != nil:
			return w, refuse("the batch has ended")
		case e.Name != nil && *e.Name != b.Name && b.StartedAt != nil:
			return w, refuse("the batch has started, and its name is fixed: it names its pull request and its branch")
		case e.Tasks == nil || slices.Equal(*e.Tasks, b.Tasks):
			return w, nil
		}

		var err error

		w.Tasks = e.Tasks
		w.Appends, err = l.relist(ctx, p, b, *e.Tasks)

		return w, err
	})
}

// relist checks the batch's new list of tasks and gives the write's appends:
// a check of every task that has not started, with an event on each that
// joins or leaves.
func (l *Loop) relist(ctx context.Context, p *pass, b store.Batch, list []int64) ([]store.TaskAppend, error) {
	facts := make([]Facts, len(b.Tasks))
	last := make([]int64, len(b.Tasks))

	for i, id := range b.Tasks {
		var err error
		if last[i], facts[i], err = l.factsOf(ctx, id); err != nil {
			return nil, err
		}
	}

	if BatchStateOf(b, facts).Complete {
		return nil, refuse("the batch is complete, so its list can no longer change")
	}

	var appends []store.TaskAppend

	for i, id := range b.Tasks {
		switch {
		case facts[i].Started && (i >= len(list) || list[i] != id):
			return nil, refuse("task %d has started and keeps its place in the batch", id)
		case facts[i].Started:
		case slices.Contains(list, id):
			appends = append(appends, store.TaskAppend{TaskID: id, ExpectLast: last[i]})
		default:
			a, err := l.leave(p, actorUser, b.Name, id, last[i])
			if err != nil {
				return nil, err
			}

			appends = append(appends, a)
		}
	}

	open := false

	for _, id := range list {
		if i := slices.Index(b.Tasks, id); i >= 0 {
			open = open || !facts[i].Verified

			continue
		}

		a, err := l.join(ctx, p, b.ProjectID, b.ID, b.Name, id)
		if err != nil {
			return nil, err
		}

		appends, open = append(appends, a), true
	}

	if b.StartedAt != nil && !open {
		return nil, refuse("the batch has started and needs a task to verify; finish the batch there instead")
	}

	return appends, nil
}

// StartBatch starts the batch from the version the caller read; the engine
// then starts its tasks, each in its turn. A batch that has started, one with
// no task and one whose project does not publish its changes, which the
// batch's one pull request needs, are refused.
func (l *Loop) StartBatch(ctx context.Context, id, version int64) error {
	return l.writeBatch(ctx, id, version, func(_ *pass, b store.Batch) (store.BatchWrite, error) {
		w := store.BatchWrite{Version: b.Version, StartedAt: new(time.UnixMilli(l.Now().UnixMilli()))}

		pr, err := l.Store.Project(ctx, b.ProjectID)
		if err != nil {
			return w, fmt.Errorf("batch %d: project %d: %w", id, b.ProjectID, err)
		}

		switch {
		case b.StartedAt != nil:
			return w, refuse("the batch has started")
		case len(b.Tasks) == 0:
			return w, refuse("the batch has no task")
		}

		// A join refuses a held issue already; the start, which runs the work, checks again.
		for _, id := range b.Tasks {
			_, f, err := l.factsOf(ctx, id)
			if err != nil {
				return w, err
			}

			if f.Import != nil && f.Import.Held() {
				return w, refuse("task %d: %s", id, heldText(f.Import))
			}
		}

		return w, publishes(pr)
	})
}

// publishes refuses the start of a batch of a project that does not publish
// its changes, which the batch's one pull request needs.
func publishes(p store.Project) error {
	sw, err := resolveSwitches(p, nil)
	if err != nil {
		return err
	}

	if !sw.Publish {
		return refuse("project %q does not publish its changes, and a batch puts its tasks' changes in one pull request", p.Name)
	}

	return nil
}

// SkipBatchTask cancels the batch's stopped current task and takes it out,
// from the version the caller read, so that the next task starts from the same
// verified commit. It is refused unless the batch runs and its current task
// waits for a person and is not its last to verify, which Finish here ends.
func (l *Loop) SkipBatchTask(ctx context.Context, id, version int64) error {
	return l.actOn(ctx, id, version, func(p *pass, b *BatchFact) (store.BatchWrite, error) {
		needs, err := l.waitsForPerson(ctx, b)
		if err != nil {
			return store.BatchWrite{}, err
		}

		if why := cannotSkip(b, needs); why != "" {
			return store.BatchWrite{}, refuse("%s", why)
		}

		i := b.State.Current
		a, err := takeOut(p, b, i, "A person skipped the task.")

		return store.BatchWrite{Version: b.Version, Tasks: new(slices.Delete(slices.Clone(b.Tasks), i, i+1)), Appends: []store.TaskAppend{a}}, err
	})
}

// FinishBatch completes the batch with its verified tasks, from the version
// the caller read: its current task is cancelled, a running session cut, and
// taken out with every task behind it, which are plain drafts. An event on
// the newest verified task restarts its watch's clocks, as a person's action
// on it does. It is refused unless the batch runs and a task is verified.
func (l *Loop) FinishBatch(ctx context.Context, id, version int64) error {
	return l.actOn(ctx, id, version, func(p *pass, b *BatchFact) (store.BatchWrite, error) {
		if why := cannotFinish(b); why != "" {
			return store.BatchWrite{}, refuse("%s", why)
		}

		at, watcher := b.State.Current, b.Tasks[b.State.Watcher]

		events, err := p.events(watcher, 0, draft{BatchFinished, actorUser, BatchFinishedPayload{Name: b.Name}})
		if err != nil {
			return store.BatchWrite{}, err
		}

		w := store.BatchWrite{
			Version: b.Version, FinishedAt: new(time.UnixMilli(l.Now().UnixMilli())), Tasks: new(slices.Clone(b.Tasks[:at])),
			Appends: []store.TaskAppend{{TaskID: watcher, ExpectLast: b.last[b.State.Watcher], Events: events}},
		}

		why := fmt.Sprintf("A person finished the batch at task %d.", b.State.Watcher+1)

		for i := at; i < len(b.Tasks); i++ {
			a, err := takeOut(p, b, i, why)
			if err != nil {
				return store.BatchWrite{}, err
			}

			w.Appends = append(w.Appends, a)
		}

		return w, nil
	})
}

// CancelBatch ends the batch, from the version the caller read: every task
// that started is cancelled, a running session cut, and stays in it; the
// others leave as plain drafts. Its pull request stays open and is no longer
// watched. It is refused before the start and once the batch has ended.
func (l *Loop) CancelBatch(ctx context.Context, id, version int64) error {
	return l.actOn(ctx, id, version, func(p *pass, b *BatchFact) (store.BatchWrite, error) {
		if why := cannotCancel(b); why != "" {
			return store.BatchWrite{}, refuse("%s", why)
		}

		end := new(time.UnixMilli(l.Now().UnixMilli()))
		w := store.BatchWrite{Version: b.Version, Tasks: &[]int64{}, CancelledAt: end, EndedAt: end}

		// A batch that runs holds no task that is done or cancelled.
		for i, task := range b.Tasks {
			d := draft{BatchLeft, actorUser, BatchLeftPayload{Name: b.Name}}
			if b.Facts[i].Started {
				d = draft{HumanCancelled, actorUser, HumanCancelledPayload{Batch: b.Name, Why: "A person cancelled the batch."}}

				*w.Tasks = append(*w.Tasks, task)
			}

			events, err := p.events(task, 0, d)
			if err != nil {
				return store.BatchWrite{}, err
			}

			w.Appends = append(w.Appends, store.TaskAppend{TaskID: task, ExpectLast: b.last[i], Events: events})
		}

		return w, nil
	})
}

// cannotCancel is why a person cannot act on the batch now, "" from its start
// until it has ended or its pull request was merged or closed.
func cannotCancel(b *BatchFact) string {
	switch {
	case b.StartedAt == nil:
		return "the batch has not started"
	case b.EndedAt != nil || b.State.over():
		return "the batch has ended"
	}

	return ""
}

// cannotFinish is why a person cannot finish the batch here, "" while it
// runs, is not complete and has a task verified.
func cannotFinish(b *BatchFact) string {
	switch why := cannotCancel(b); {
	case why != "":
		return why
	case b.State.Complete:
		return "the batch is complete"
	case b.State.Watcher < 0:
		return "no task of the batch is verified, so there is nothing to finish it with; cancel the batch instead"
	}

	return ""
}

// cannotSkip is why a person cannot skip the batch's current task, "" while
// the batch runs, is not complete, and that task waits for a person, needs
// says, and is not its last to verify.
func cannotSkip(b *BatchFact, needs bool) string {
	at := b.State.Current

	switch why := cannotCancel(b); {
	case why != "":
		return why
	case b.State.Complete:
		return "the batch is complete"
	case !needs:
		return fmt.Sprintf("task %d of the batch does not wait for a person", at+1)
	case at == len(b.Tasks)-1:
		return fmt.Sprintf("task %d is the batch's last task to verify; finish or cancel the batch instead", at+1)
	}

	return ""
}

// waitsForPerson reports whether the batch's current task waits for a person,
// as the batch's row says.
func (l *Loop) waitsForPerson(ctx context.Context, b *BatchFact) (bool, error) {
	if b.State.Current < 0 {
		return false, nil
	}

	s, _, err := l.snapshot(ctx, b.Tasks[b.State.Current], batchReads{b.ID: b})

	return err == nil && NeedsYou(s), err
}

// takeOut is the append that takes the batch's task at i out of it, a
// person's act: cancelled first, for why, when it has started.
func takeOut(p *pass, b *BatchFact, i int, why string) (store.TaskAppend, error) {
	var drafts []draft
	if b.Facts[i].Started {
		drafts = append(drafts, draft{HumanCancelled, actorUser, HumanCancelledPayload{Batch: b.Name, Why: why}})
	}

	events, err := p.events(b.Tasks[i], 0, append(drafts, draft{BatchLeft, actorUser, BatchLeftPayload{Name: b.Name}})...)

	return store.TaskAppend{TaskID: b.Tasks[i], ExpectLast: b.last[i], Events: events}, err
}

// actOn writes a person's action on the batch, which build makes from the
// batch and its tasks' facts, as writeBatch does.
func (l *Loop) actOn(ctx context.Context, id, version int64, build func(*pass, *BatchFact) (store.BatchWrite, error)) error {
	return l.writeBatch(ctx, id, version, func(p *pass, row store.Batch) (store.BatchWrite, error) {
		b, err := l.batchFacts(ctx, row)
		if err != nil {
			return store.BatchWrite{}, err
		}

		return build(p, b)
	})
}

// step takes the batch's next step when DecideBatch gives one: its settle, or
// the start of its current task when admit takes that task (nil takes all). A
// scheduler that admits only some tasks watches none of a batch's unless it
// admits them, so the only settle it finds is one a stop cut. A start is one
// write that loses to any change of the batch or of the task since they were
// read, and refuses nothing a person's start refuses: those are stops at the
// task's prepare, never a refusal at every pass. It returns the batch as it
// read it.
func (l *Loop) step(ctx context.Context, row store.Batch, admit func(store.Task) bool) (*BatchFact, error) {
	b, err := l.batchFacts(ctx, row)
	if err != nil {
		return nil, err
	}

	a := DecideBatch(*b)

	switch a.Kind {
	case KindNone:
		return b, nil
	case KindSettle:
		// A person's write since the row was read, as a skip that takes out the
		// task it cancels, would read as a close: settle only at that version.
		if now, err := l.Store.Batch(ctx, row.ID); err != nil || now.Version != row.Version {
			return b, err
		}

		return b, l.settle(ctx, b)
	}

	// No held issue is in a started batch, as its join and the start refuse it;
	// a turn never starts one either way.
	if f := b.Facts[slices.Index(row.Tasks, a.Task)]; f.Import != nil && f.Import.Held() {
		return b, nil
	}

	if admit != nil {
		t, err := l.Store.Task(ctx, a.Task)
		if err != nil || !admit(t) {
			return b, err
		}
	}

	p, err := l.newPass(ctx, a.Task)
	if err != nil {
		return b, err
	}

	events, err := p.events(a.Task, 0, draft{TaskStarted, actorEngine, TaskStartedPayload{Batch: row.Name}})
	if err != nil {
		return b, err
	}

	_, err = l.Store.WriteBatch(ctx, row.ID, store.BatchWrite{Version: row.Version, Appends: []store.TaskAppend{
		{TaskID: a.Task, ExpectLast: b.last[slices.Index(row.Tasks, a.Task)], Events: events},
	}})
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
		return b, nil
	}

	return b, err
}

// settle ends a batch whose pull request was merged or closed, from its tasks'
// facts, each step safe to repeat after a stop in the middle: a merge in the
// log of each verified task whose change the merge holds; the cancel of every
// other task that started, which cuts a running session as a person's cancel
// does; then, in one write with the batch's end, the tasks that never started
// taken out as plain drafts. The engine writes each, naming the batch.
func (l *Loop) settle(ctx context.Context, b *BatchFact) error {
	p, err := l.newPass(ctx, 0)
	if err != nil {
		return err
	}

	what := "was closed without a merge"
	if b.State.Status == StatusDone {
		what = "was merged before this task's change was in it"
	}

	why := "The batch's pull request " + what + "."
	if pr := b.State.PR; pr != nil {
		why = fmt.Sprintf("Pull request %s %s.", pr.URL, what)
	}

	held := b.held()
	w := store.BatchWrite{Version: b.Version, Tasks: &[]int64{}, EndedAt: new(time.UnixMilli(l.Now().UnixMilli()))}

	for i, id := range b.Tasks {
		f := b.Facts[i]

		var d draft

		switch {
		case !f.Started:
			a, err := l.leave(p, actorEngine, b.Name, id, b.last[i])
			if err != nil {
				return err
			}

			w.Appends = append(w.Appends, a)

			continue
		case f.Merged || f.Cancelled:
		case f.Verified && i <= held:
			d = draft{Merged, actorEngine, MergedPayload{Batch: b.Name}}
		default:
			d = draft{HumanCancelled, actorEngine, HumanCancelledPayload{Batch: b.Name, Why: why}}
		}

		*w.Tasks = append(*w.Tasks, id)

		if d.typ != "" {
			if err := p.record(ctx, id, d); err != nil {
				return err
			}
		}
	}

	if _, err := l.Store.WriteBatch(ctx, b.ID, w); err != nil && !errors.Is(err, store.ErrConflict) {
		return fmt.Errorf("batch %d: settle: %w", b.ID, err)
	}

	return nil
}

// DeleteBatch deletes a batch that has not started, from the version the
// caller read. Its tasks stay, as plain drafts.
func (l *Loop) DeleteBatch(ctx context.Context, id, version int64) error {
	return l.writeBatch(ctx, id, version, func(p *pass, b store.Batch) (store.BatchWrite, error) {
		w := store.BatchWrite{Version: b.Version, Delete: true}
		if b.StartedAt != nil {
			return w, refuse("the batch has started; cancel it instead")
		}

		for _, task := range b.Tasks {
			last, err := l.Store.LastEventID(ctx, task)
			if err != nil {
				return w, fmt.Errorf("task %d: %w", task, err)
			}

			a, err := l.leave(p, actorUser, b.Name, task, last)
			if err != nil {
				return w, err
			}

			w.Appends = append(w.Appends, a)
		}

		return w, nil
	})
}

// writeBatch reads the batch and writes what build makes of it, all or nothing,
// while the batch is at the version the caller read and every task build
// checks is at the event it read. A task's newer event, as a running session
// writes them, has it read and build again, up to maxConflicts times; a
// batch at another version is store.ErrConflict.
func (l *Loop) writeBatch(ctx context.Context, id, version int64, build func(*pass, store.Batch) (store.BatchWrite, error)) error {
	p, err := l.newPass(ctx, 0)
	if err != nil {
		return err
	}

	for range maxConflicts {
		b, err := l.Store.Batch(ctx, id)
		if err != nil {
			return err
		}

		if b.Version != version {
			return fmt.Errorf("batch %d is at version %d, not %d: %w", id, b.Version, version, store.ErrConflict)
		}

		w, err := build(p, b)
		if err != nil {
			return err
		}

		if _, err = l.Store.WriteBatch(ctx, id, w); !errors.Is(err, store.ErrConflict) {
			return err
		}
	}

	return fmt.Errorf("batch %d: %d writes in a row lost to its tasks' events: %w", id, maxConflicts, store.ErrConflict)
}

// join checks that the task may join the batch batchID (0 for a new one) of
// the project, and gives the append that records it: a task of the project
// that has not started, is in no other batch and depends on no task. The
// task's newest event is read first, so the write loses to anything after it.
func (l *Loop) join(ctx context.Context, p *pass, projectID, batchID int64, name string, taskID int64) (store.TaskAppend, error) {
	t, err := l.Store.Task(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		return store.TaskAppend{}, refuse("task %d does not exist", taskID)
	}

	if err != nil {
		return store.TaskAppend{}, fmt.Errorf("task %d: %w", taskID, err)
	}

	last, f, err := l.factsOf(ctx, taskID)
	if err != nil {
		return store.TaskAppend{}, err
	}

	place, err := l.Store.TaskBatch(ctx, taskID)
	if err != nil {
		return store.TaskAppend{}, err
	}

	deps, err := l.Store.TaskDeps(ctx, taskID)
	if err != nil {
		return store.TaskAppend{}, fmt.Errorf("task %d: %w", taskID, err)
	}

	switch s := StatusOf(f); {
	case t.ProjectID != projectID:
		return store.TaskAppend{}, refuse("task %d is a task of another project", taskID)
	case s != StatusDraft:
		return store.TaskAppend{}, refuse("task %d is %s, and only a draft joins a batch", taskID, s)
	case f.Import != nil && f.Import.Held():
		return store.TaskAppend{}, refuse("task %d: %s", taskID, heldText(f.Import))
	case place.BatchID != 0 && place.BatchID != batchID:
		return store.TaskAppend{}, refuse("task %d is in the batch %q", taskID, place.Name)
	case len(deps) > 0:
		return store.TaskAppend{}, refuse("task %d depends on other tasks, and a task of a batch runs in the batch's order", taskID)
	}

	events, err := p.events(taskID, 0, draft{BatchJoined, actorUser, BatchJoinedPayload{Name: name}})

	return store.TaskAppend{TaskID: taskID, ExpectLast: last, Events: events}, err
}

// leave is the append that records the task leaving the batch called name, by
// actor, written only while last is its newest event.
func (l *Loop) leave(p *pass, actor, name string, taskID, last int64) (store.TaskAppend, error) {
	events, err := p.events(taskID, 0, draft{BatchLeft, actor, BatchLeftPayload{Name: name}})

	return store.TaskAppend{TaskID: taskID, ExpectLast: last, Events: events}, err
}

// factsOf reads the task's newest event, then its facts, which cover every
// event up to it.
func (l *Loop) factsOf(ctx context.Context, taskID int64) (int64, Facts, error) {
	last, err := l.Store.LastEventID(ctx, taskID)
	if err != nil {
		return 0, Facts{}, fmt.Errorf("task %d: %w", taskID, err)
	}

	events, err := l.Store.EventsOmitting(ctx, taskID, ProgressTypes...)
	if err != nil {
		return 0, Facts{}, fmt.Errorf("task %d: %w", taskID, err)
	}

	return last, Reduce(events), nil
}

// checkList refuses a list of tasks over MaxBatchTasks or with a task twice.
func checkList(tasks []int64) error {
	if len(tasks) > MaxBatchTasks {
		return refuse("a batch holds at most %d tasks", MaxBatchTasks)
	}

	for i, id := range tasks {
		if slices.Contains(tasks[:i], id) {
			return refuse("task %d is in the list twice", id)
		}
	}

	return nil
}
