package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/mhersson/cavu/internal/store"
)

// ErrRefused is wrapped by every refusal of a task's content or of a human
// action its state makes meaningless, and by nothing else.
var ErrRefused = errors.New("refused")

// ErrNoBaseline is wrapped, beside ErrRefused, by the refusal to start a task
// whose project has neither a passed baseline nor a waived verify.
var ErrNoBaseline = errors.New("neither a passed baseline nor a waived verify")

const maxTitle = 200

// AddTask stores a new draft task that holds only what a task may hold, and its
// dependencies, and with start starts it. A start the project cannot take is
// refused before anything is stored.
func (l *Loop) AddTask(ctx context.Context, t store.Task, dependsOn []int64, start bool) (store.Task, error) {
	if err := checkTitle(t.Title); err != nil {
		return store.Task{}, err
	}

	if start {
		p, err := l.Store.Project(ctx, t.ProjectID)
		if err != nil {
			return store.Task{}, fmt.Errorf("project %d: %w", t.ProjectID, err)
		}

		if !Runnable(p) {
			return store.Task{}, noBaseline(p)
		}
	}

	if err := checkDeps(ctx, l.Store, 0, dependsOn); err != nil {
		return store.Task{}, err
	}

	t, err := l.Store.CreateTask(ctx, t)
	if err != nil {
		return store.Task{}, err
	}

	if err := l.Store.SetTaskDeps(ctx, t.ID, dependsOn); err != nil {
		return store.Task{}, fmt.Errorf("task %d: %w", t.ID, err)
	}

	if start {
		if err := l.Start(ctx, t.ID); err != nil {
			return store.Task{}, err
		}
	}

	return t, nil
}

func noBaseline(p store.Project) error {
	return refuse("project %q has %w", p.Name, ErrNoBaseline)
}

// EditTask writes what e sets of the task's title, body and dependencies and
// removes its images e.RemoveImages while the task is a draft, in a write that
// loses to the start. A field e leaves out keeps its value as it stands when
// the edit commits. The changes are committed together, and on an error none
// of them is.
func EditTask(ctx context.Context, s Store, taskID int64, e store.TaskEdit) error {
	if e.Title != nil {
		if err := checkTitle(*e.Title); err != nil {
			return err
		}
	}

	content := e.Title != nil || e.Body != nil || len(e.RemoveImages) > 0

	if err := editable(ctx, s, taskID, content); err != nil {
		return err
	}

	if e.DependsOn != nil {
		if err := checkDeps(ctx, s, taskID, *e.DependsOn); err != nil {
			return err
		}
	}

	return whileEditable(ctx, s, taskID, content, func(last int64) error {
		if e.DependsOn != nil && len(*e.DependsOn) > 0 {
			place, err := s.TaskBatch(ctx, taskID)
			if err != nil {
				return err
			}

			if place.BatchID != 0 {
				return refuse("task %d is in the batch %q, which gives it its order; it takes no dependencies", taskID, place.Name)
			}
		}

		return s.EditTask(ctx, taskID, e, last)
	})
}

// editable refuses a task that is not a draft. The start, not the run, is the
// cutoff: the scheduler reads a started task's dependencies before it records
// its run, so an edit in between would not reach that run. A restored draft is
// editable again until it is started. An edit of content, the title, the body
// or the images, is refused too while the task's issue is held: a screen's
// verdict holds for what it read, and the verdict comes as an event, which
// an edit at an earlier one loses to.
func editable(ctx context.Context, s Store, id int64, content bool) error {
	if _, err := s.Task(ctx, id); err != nil {
		return fmt.Errorf("task %d: %w", id, err)
	}

	events, err := s.EventsOmitting(ctx, id, ProgressTypes...)
	if err != nil {
		return fmt.Errorf("task %d: %w", id, err)
	}

	f := Reduce(events)

	switch StatusOf(f) {
	case StatusDraft:
		if content && f.Import != nil && f.Import.Held() {
			return refuse("task %d: its issue is held for its screen, which reads its title, body and images as they are; they change once the issue passes or is approved", id)
		}

		return nil
	case StatusCancelled:
		return refuse("task %d is cancelled", id)
	default:
		return refuse("task %d has been started", id)
	}
}

// whileEditable calls write with the id of the task's newest event when
// editable allows an edit at that event, and again after each write that lost
// to a newer one with store.ErrConflict, up to maxConflicts times. write is
// to change the task only while last is still its newest event.
func whileEditable(ctx context.Context, s Store, taskID int64, content bool, write func(last int64) error) error {
	var err error

	for range maxConflicts {
		var last int64

		// Read before editable reads the events, so the rule saw every event up to last.
		if last, err = s.LastEventID(ctx, taskID); err != nil {
			return fmt.Errorf("task %d: %w", taskID, err)
		}

		if err = editable(ctx, s, taskID, content); err != nil {
			return err
		}

		if err = write(last); !errors.Is(err, store.ErrConflict) {
			break
		}
	}

	if err != nil {
		return fmt.Errorf("task %d: %w", taskID, err)
	}

	return nil
}

func checkTitle(title string) error { return checkLine("title", title) }

// checkLine refuses a one-line text, what, that is blank, too long or not one line.
func checkLine(what, s string) error {
	switch {
	case strings.TrimSpace(s) == "":
		return refuse("%s is required", what)
	case utf8.RuneCountInString(s) > maxTitle:
		return refuse("%s is over %d characters", what, maxTitle)
	case strings.ContainsFunc(s, unicode.IsControl):
		return refuse("%s holds a line break or another control character", what)
	}

	return nil
}

// checkDeps refuses a dependency that does not exist, and one that is the task
// itself or leads back to it. A new task, id 0, has nothing that leads back to it.
func checkDeps(ctx context.Context, s Store, taskID int64, dependsOn []int64) error {
	for _, d := range dependsOn {
		if _, err := s.Task(ctx, d); errors.Is(err, store.ErrNotFound) {
			return refuse("task %d does not exist", d)
		} else if err != nil {
			return fmt.Errorf("dependency %d: %w", d, err)
		}
	}

	if taskID == 0 {
		return nil
	}

	seen, next := map[int64]bool{}, slices.Clone(dependsOn)

	for len(next) > 0 {
		d := next[len(next)-1]
		next = next[:len(next)-1]

		if d == taskID {
			return refuse("task %d would wait on itself", taskID)
		}

		if seen[d] {
			continue
		}

		seen[d] = true

		more, err := s.TaskDeps(ctx, d)
		if err != nil {
			return fmt.Errorf("dependency %d: %w", d, err)
		}

		next = append(next, more...)
	}

	return nil
}

// Start records that a person started a draft task. A started task is left
// as it is. A cancelled task, one imported from an issue that neither passed
// its screen nor was approved, one whose project has neither a passed baseline
// nor a waived verify, and one whose images hold more than
// TaskImagesMaxBytes together, is refused.
func (l *Loop) Start(ctx context.Context, taskID int64) error {
	held, err := imagesOver(ctx, l.Store, taskID)
	if err != nil {
		return err
	}

	return l.human(ctx, taskID, TaskStarted, struct{}{}, func(f Facts, p store.Project, b *store.Batch) (bool, error) {
		switch {
		case f.Cancelled:
			return false, refuse("the task is cancelled")
		case f.Started:
			return false, nil
		case b != nil && b.StartedAt == nil:
			return false, refuse("the task is in the batch %q: start the batch, which starts the task in its turn", b.Name)
		case b != nil:
			return false, refuse("the task is in the batch %q, which starts it in its turn", b.Name)
		case f.Import != nil && f.Import.Held():
			return false, heldRefusal(f.Import)
		case !Runnable(p):
			return false, noBaseline(p)
		case held != "":
			return false, refuse("%v; remove images to start it", imagesFull(held))
		}

		return true, nil
	})
}

// Answer records a person's answer to the question that stopped the task.
func (l *Loop) Answer(ctx context.Context, taskID int64, text string) error {
	text = strings.TrimSpace(text)

	return l.human(ctx, taskID, HumanAnswered, HumanAnsweredPayload{Text: text}, func(f Facts, _ store.Project, _ *store.Batch) (bool, error) {
		switch {
		case f.OpenStop == nil || f.OpenStop.Reason != StopQuestion:
			return false, refuse("the task has no open question")
		case text == "":
			return false, refuse("the answer is blank")
		}

		return true, nil
	})
}

// Retry records a person's retry of the open stop on a task that is not
// cancelled, or of the screen of an imported issue whose newest screens gave no verdict.
func (l *Loop) Retry(ctx context.Context, taskID int64) error {
	if _, f, err := l.factsOf(ctx, taskID); err != nil {
		return err
	} else if screenRetriable(f) {
		return l.retryScreen(ctx, taskID)
	}

	return l.human(ctx, taskID, HumanRetried, struct{}{}, func(f Facts, _ store.Project, _ *store.Batch) (bool, error) {
		switch {
		case f.Cancelled:
			return false, refuse("the task is cancelled")
		case f.OpenStop == nil:
			return false, refuse("the task has no open stop")
		}

		return true, nil
	})
}

// Cancel records that a person cancelled a task that is not yet cancelled or
// done, and takes it out of its batch. A task of a started batch is refused:
// its batch's actions end it.
func (l *Loop) Cancel(ctx context.Context, taskID int64) error {
	return l.human(ctx, taskID, HumanCancelled, struct{}{}, func(f Facts, _ store.Project, b *store.Batch) (bool, error) {
		switch s := StatusOf(f); {
		case s == StatusCancelled || s == StatusDone:
			return false, refuse("the task is %s", s)
		case b != nil && b.StartedAt != nil && f.Verified:
			return false, refuse("the task is in the batch %q, which has started: cancel the batch instead", b.Name)
		case b != nil && b.StartedAt != nil && f.Started:
			return false, refuse("the task is in the batch %q, which has started: skip the task, finish the batch or cancel the batch instead", b.Name)
		case b != nil && b.StartedAt != nil:
			return false, refuse("the task is in the batch %q, which has started: take it out of the batch first", b.Name)
		}

		return true, nil
	})
}

// Restore returns a cancelled task to draft after its run and home have been
// released, out of any batch. A task that ran in a batch loses its base
// commit, which was the batch's: alone, it starts from the base branch.
func (l *Loop) Restore(ctx context.Context, taskID int64) error {
	t, err := l.Store.Task(ctx, taskID)
	if err != nil {
		return fmt.Errorf("task %d: %w", taskID, err)
	}

	lock, err := l.lockProject(t.ProjectID, syscall.LOCK_SH)
	if err != nil {
		return err
	}
	defer lock.Close()

	return l.human(ctx, taskID, HumanRestored, struct{}{}, func(f Facts, p store.Project, _ *store.Batch) (bool, error) {
		if why := restoreRefusal(t, p, f); why != "" {
			return false, refuse("%s", why)
		}

		if f.RestorePending {
			return false, nil
		}

		// Cleared before the restore is recorded: a cancelled task runs on no base commit.
		if f.BatchRun {
			if err := l.clearBaseCommit(ctx, taskID); err != nil {
				return false, err
			}
		}

		return true, nil
	})
}

func restoreRefusal(t store.Task, p store.Project, f Facts) string {
	switch {
	case StatusOf(f) != StatusCancelled:
		return "only a cancelled task can be restored"
	case p.RemovedAt != nil:
		return fmt.Sprintf("project %q has been removed", p.Name)
	case t.ReplayID != 0:
		return "a replay's copy of a task is kept for comparison"
	case f.Import != nil && f.Import.State == ImportDismissed:
		return "a person dismissed the task's issue"
	default:
		return ""
	}
}

// Done records that the change of a task in review, which has no pull
// request and is in no batch, was merged.
func (l *Loop) Done(ctx context.Context, taskID int64) error {
	return l.human(ctx, taskID, Merged, struct{}{}, func(f Facts, _ store.Project, b *store.Batch) (bool, error) {
		switch {
		case b != nil:
			return false, refuse("the task is in the batch %q, whose pull request's merge makes it done", b.Name)
		case f.PR != nil:
			return false, refuse("the task has a pull request, %s", f.PR.URL)
		}

		if s := StatusOf(f); s != StatusInReview {
			return false, refuse("the task is %s, not %s", s, StatusInReview)
		}

		return true, nil
	})
}

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrRefused}, args...)...)
}

// human records the user's event after guard allows it on the task's events
// and its batch, nil for none (false: refuse with its error, or with none do
// nothing); a write that lost to a newer event reads and guards again, up to
// maxConflicts times. A cancel or a restore takes the task out of its batch in
// the same write.
func (l *Loop) human(ctx context.Context, taskID int64, typ string, payload any, guard func(Facts, store.Project, *store.Batch) (bool, error)) error {
	var err error

	for range maxConflicts {
		if err = l.humanOnce(ctx, taskID, typ, payload, guard); !errors.Is(err, store.ErrConflict) {
			return err
		}
	}

	return err
}

func (l *Loop) humanOnce(ctx context.Context, taskID int64, typ string, payload any, guard func(Facts, store.Project, *store.Batch) (bool, error)) error {
	t, err := l.Store.Task(ctx, taskID)
	if err != nil {
		return fmt.Errorf("task %d: %w", taskID, err)
	}

	proj, err := l.Store.Project(ctx, t.ProjectID)
	if err != nil {
		return fmt.Errorf("task %d: project: %w", taskID, err)
	}

	events, err := l.Store.Events(ctx, taskID, 0, 0)
	if err != nil {
		return fmt.Errorf("task %d: %w", taskID, err)
	}

	var last int64
	if len(events) > 0 {
		last = events[len(events)-1].ID
	}

	b, err := l.batchOf(ctx, taskID)
	if err != nil {
		return err
	}

	if ok, err := guard(Reduce(events), proj, b); !ok {
		return err
	}

	p, err := l.newPass(ctx, taskID)
	if err != nil {
		return err
	}

	if b == nil || typ != HumanCancelled && typ != HumanRestored {
		return p.write(ctx, last, 0, nil, draft{typ, actorUser, payload})
	}

	events, err = p.events(taskID, 0, draft{typ, actorUser, payload}, draft{BatchLeft, actorUser, BatchLeftPayload{Name: b.Name}})
	if err != nil {
		return err
	}

	rest := slices.DeleteFunc(slices.Clone(b.Tasks), func(id int64) bool { return id == taskID })
	if _, err := l.Store.WriteBatch(ctx, b.ID, store.BatchWrite{
		Version: b.Version, Tasks: &rest, Appends: []store.TaskAppend{{TaskID: taskID, ExpectLast: last, Events: events}},
	}); err != nil {
		return fmt.Errorf("task %d: %s: %w", taskID, typ, err)
	}

	return nil
}

// batchOf reads the batch the task is in, nil when it is in none.
func (l *Loop) batchOf(ctx context.Context, taskID int64) (*store.Batch, error) {
	place, err := l.Store.TaskBatch(ctx, taskID)
	if err != nil || place.BatchID == 0 {
		return nil, err
	}

	b, err := l.Store.Batch(ctx, place.BatchID)
	if err != nil {
		return nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	return &b, nil
}

// clearBaseCommit forgets the base commit an earlier run of the task recorded.
func (l *Loop) clearBaseCommit(ctx context.Context, taskID int64) error {
	t, err := l.Store.Task(ctx, taskID)
	if err == nil && t.BaseCommit != "" {
		t.BaseCommit = ""
		err = l.Store.UpdateTask(ctx, t)
	}

	if err != nil {
		return fmt.Errorf("task %d: base commit: %w", taskID, err)
	}

	return nil
}
