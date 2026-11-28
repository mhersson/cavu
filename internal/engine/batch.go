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
		return b, l.settle(ctx, b)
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
// checks is at the event it read. Anything else is store.ErrConflict.
func (l *Loop) writeBatch(ctx context.Context, id, version int64, build func(*pass, store.Batch) (store.BatchWrite, error)) error {
	b, err := l.Store.Batch(ctx, id)
	if err != nil {
		return err
	}

	if b.Version != version {
		return fmt.Errorf("batch %d is at version %d, not %d: %w", id, b.Version, version, store.ErrConflict)
	}

	p, err := l.newPass(ctx, 0)
	if err != nil {
		return err
	}

	w, err := build(p, b)
	if err != nil {
		return err
	}

	_, err = l.Store.WriteBatch(ctx, id, w)

	return err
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
