package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
)

func init() {
	commands["batch"] = command{
		summary: "batch add | list | show | edit | start | run | skip | finish | cancel | delete: line up a project's draft tasks as a batch, read one, change one, run one, or act on one",
		run:     runBatch,
	}
}

const (
	batchAddUsage    = "cavu batch add PROJECT --name NAME --tasks ID[,ID]... [--start] [--data-dir DIR]"
	batchListUsage   = "cavu batch list [--project PROJECT] [--data-dir DIR]"
	batchShowUsage   = "cavu batch show ID [--data-dir DIR]"
	batchEditUsage   = "cavu batch edit ID [--name NAME] [--tasks ID[,ID]...] [--data-dir DIR]"
	batchStartUsage  = "cavu batch start ID [--data-dir DIR]"
	batchRunUsage    = "cavu batch run ID [--data-dir DIR]"
	batchSkipUsage   = "cavu batch skip ID [--data-dir DIR]"
	batchFinishUsage = "cavu batch finish ID [--data-dir DIR]"
	batchCancelUsage = "cavu batch cancel ID [--data-dir DIR]"
	batchDeleteUsage = "cavu batch delete ID [--data-dir DIR]"
)

func runBatch(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer) error {
	if len(args) > 0 {
		rest := args[1:]

		switch args[0] {
		case "add":
			return batchAdd(ctx, rest, stdout, stderr)
		case "list":
			return batchList(ctx, rest, stdout, stderr)
		case "show":
			return batchShow(ctx, rest, stdout, stderr)
		case "edit":
			return batchEdit(ctx, rest, stderr)
		case "start":
			return onID(ctx, "batch", newVerbFlags(batchStartUsage, stderr), rest, func(a *app, id int64) error {
				return fromVersion(ctx, a, id, "start", func(b store.Batch) error { return a.actions().StartBatch(ctx, id, b.Version) })
			})
		case "run":
			return batchRun(ctx, rest, stdout, stderr)
		case "skip":
			return batchAct(ctx, "skip", batchSkipUsage, rest, stdout, stderr, (*engine.Loop).SkipBatchTask)
		case "finish":
			return batchAct(ctx, "finish", batchFinishUsage, rest, stdout, stderr, (*engine.Loop).FinishBatch)
		case "cancel":
			return batchAct(ctx, "cancel", batchCancelUsage, rest, stdout, stderr, (*engine.Loop).CancelBatch)
		case "delete":
			return batchDelete(ctx, rest, stdout, stderr)
		}
	}

	usage := strings.Join([]string{
		batchAddUsage, batchListUsage, batchShowUsage, batchEditUsage, batchStartUsage, batchRunUsage,
		batchSkipUsage, batchFinishUsage, batchCancelUsage, batchDeleteUsage,
	}, "\n       ")

	return newVerbFlags(usage, stderr).helpOr(args)
}

// fromVersion calls write with the batch as read now, whose version write
// writes from, and says to run the verb again when the batch changed before
// the write landed.
func fromVersion(ctx context.Context, a *app, id int64, verb string, write func(store.Batch) error) error {
	b, err := a.store.Batch(ctx, id)
	if err != nil {
		return err
	}

	err = write(b)
	if errors.Is(err, store.ErrConflict) {
		return fmt.Errorf("batch %d changed while this ran; run cavu batch %s again: %w", id, verb, err)
	}

	return err
}

func batchAdd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := newVerbFlags(batchAddUsage, stderr)
	name := f.String("name", "", "one line of at most 200 characters: the title of the batch's pull request, whose branch is named after it")
	tasks := f.String("tasks", "", "the project's draft tasks the batch runs, as ids in their order separated by commas")
	start := f.Bool("start", false, "start the batch as well")

	project, err := f.parse(args, 1)
	if err != nil {
		return err
	}

	list, err := taskIDs(*tasks)
	if err != nil {
		return err
	}

	a, err := f.open(ctx)
	if err != nil {
		return err
	}
	defer a.close()

	p, err := a.store.ProjectByName(ctx, project[0])
	if err != nil {
		return fmt.Errorf("project %q: %w", project[0], err)
	}

	b, err := a.actions().CreateBatch(ctx, p.ID, *name, list, *start)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintln(stdout, b.ID)

	return err
}

func batchList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := newVerbFlags(batchListUsage, stderr)
	project := f.String("project", "", "list only the batches of this project")

	if _, err := f.parse(args, 0); err != nil {
		return err
	}

	a, err := f.open(ctx)
	if err != nil {
		return err
	}
	defer a.close()

	var q engine.BatchQuery

	if *project != "" {
		p, err := a.store.ProjectByName(ctx, *project)
		if err != nil {
			return fmt.Errorf("project %q: %w", *project, err)
		}

		q.ProjectID = p.ID
	}

	rows, err := a.actions().Batches(ctx, q, nil)
	if err != nil {
		return err
	}

	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tPROJECT\tSTATUS\tVERIFIED\tNEEDS YOU\tNAME")

	for _, r := range rows {
		var needs string
		if r.NeedsTask != nil {
			needs = fmt.Sprintf("%s on task %d", r.Needs, *r.NeedsTask)
		}

		fmt.Fprintf(w, "%d\t%s\t%s\t%d of %d\t%s\t%s\n", r.ID, r.Project, r.Status, r.Verified, r.Size, needs, r.Name)
	}

	return w.Flush()
}

func batchShow(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return onID(ctx, "batch", newVerbFlags(batchShowUsage, stderr), args, func(a *app, id int64) error {
		var pauses engine.Pauses
		if err := pauses.Read(ctx, a.store); err != nil {
			return err
		}

		l := a.actions()
		l.Paused = pauses.Of

		v, err := l.BatchView(ctx, id, nil)
		if err != nil {
			return err
		}

		printBatch(stdout, v)

		return nil
	})
}

// printBatch prints what a person reads about the batch: its state, each task
// in its place with its mark and its stop's reason, what the batch needs of a
// person and on which task, why it waits, its pull request with how many of
// its tasks it holds, its branch, its time from its start to its tasks' newest
// event, and its tasks' cost summed.
func printBatch(w io.Writer, v engine.BatchView) {
	fmt.Fprintf(w, "batch:   %d\nname:    %s\nproject: %s\nstatus:  %s\nversion: %d\n", v.ID, v.Name, v.Project, v.Status, v.Version)

	for i, t := range v.Tasks {
		fmt.Fprintf(w, "task:    %d %s %d %s", i+1, t.Mark, t.ID, t.Title)

		if t.StopReason != "" {
			fmt.Fprintf(w, " (%s)", t.StopReason)
		}

		fmt.Fprintln(w)

		if a := t.Agent; a != nil {
			fmt.Fprintf(w, "         %s %s, %d turns, %d tokens\n", a.Harness, roleText(a.Model, a.Effort), t.Turns, t.Tokens)
		}
	}

	if v.NeedsTask != nil {
		fmt.Fprintf(w, "needs:   you: %s on task %d (%d of %d), since %s\n",
			v.Needs, *v.NeedsTask, *v.NeedsPosition, v.Size, v.NeedsYouSince.Local().Format(time.DateTime))
	}

	if v.Waiting != "" {
		fmt.Fprintf(w, "wait:    %s\n", v.Waiting)
	}

	if pr := v.PullRequest; pr != nil {
		printPullRequest(w, pr)
		fmt.Fprintf(w, "holds:   %d of %d tasks\n", v.Verified, v.Size)
	}

	fmt.Fprintf(w, "branch:  %s\nduration: %s\n", v.Branch, (time.Duration(v.DurationMS) * time.Millisecond).Round(time.Second))
	printCost(w, v.Estimate)
}

// batchEdit changes only the name and the list of tasks it is given; --tasks
// is the whole list in order.
func batchEdit(ctx context.Context, args []string, stderr io.Writer) error {
	f := newVerbFlags(batchEditUsage, stderr)
	name := f.String("name", "", "one line of at most 200 characters; fixed once the batch starts")
	tasks := f.String("tasks", "", "the batch's whole list of tasks, as ids in their order separated by commas")

	return onID(ctx, "batch", f, args, func(a *app, id int64) error {
		given := f.given()

		var e engine.BatchEdit

		if given["name"] {
			e.Name = name
		}

		if given["tasks"] {
			list, err := taskIDs(*tasks)
			if err != nil {
				return err
			}

			e.Tasks = &list
		}

		return fromVersion(ctx, a, id, "edit", func(b store.Batch) error { return a.actions().EditBatch(ctx, id, b.Version, e) })
	})
}

// batchDelete deletes a batch that has not started, and names the tasks it
// leaves as plain drafts.
func batchDelete(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return onID(ctx, "batch", newVerbFlags(batchDeleteUsage, stderr), args, func(a *app, id int64) error {
		var tasks []string

		err := fromVersion(ctx, a, id, "delete", func(b store.Batch) error {
			for _, task := range b.Tasks {
				tasks = append(tasks, strconv.FormatInt(task, 10))
			}

			return a.actions().DeleteBatch(ctx, id, b.Version)
		})
		if err != nil {
			return err
		}

		fmt.Fprintf(stdout, "deleted batch %d\n", id)

		if len(tasks) > 0 {
			fmt.Fprintf(stdout, "its tasks stay, as drafts: %s\n", strings.Join(tasks, ", "))
		}

		return nil
	})
}

// batchAct writes act from the batch's version, then says in one line what it
// did, read from the batch and the tasks it held as they are now: those
// cancelled, those that are plain drafts again, and the pull request a cancel
// leaves open.
func batchAct(ctx context.Context, verb, usage string, args []string, stdout, stderr io.Writer, act func(*engine.Loop, context.Context, int64, int64) error) error {
	return onID(ctx, "batch", newVerbFlags(usage, stderr), args, func(a *app, id int64) error {
		l := a.actions()

		var held []int64

		err := fromVersion(ctx, a, id, verb, func(b store.Batch) error {
			held = b.Tasks

			return act(l, ctx, id, b.Version)
		})
		if err != nil {
			return err
		}

		v, err := l.BatchView(ctx, id, nil)
		if err != nil {
			return err
		}

		var cancelled, drafts []string

		for _, task := range held {
			f, err := factsOf(ctx, a.store, task)
			if err != nil {
				return err
			}

			switch s := engine.StatusOf(f); {
			case s == engine.StatusCancelled:
				cancelled = append(cancelled, strconv.FormatInt(task, 10))
			case s == engine.StatusDraft && !slices.Contains(v.TaskIDs, task):
				drafts = append(drafts, strconv.FormatInt(task, 10))
			}
		}

		var did []string

		if len(cancelled) > 0 {
			did = append(did, tasksAre(cancelled, "cancelled", "cancelled"))
		}

		if len(drafts) > 0 {
			did = append(did, tasksAre(drafts, "a draft again", "drafts again"))
		}

		var head string

		switch verb {
		case "skip":
			head = fmt.Sprintf("skipped a task of batch %d", id)
		case "finish":
			head = fmt.Sprintf("finished batch %d with %d of %d tasks verified", id, v.Verified, len(held))
		case "cancel":
			head = fmt.Sprintf("cancelled batch %d", id)

			if v.PullRequest != nil {
				did = append(did, fmt.Sprintf("its pull request %s stays open, and cavu no longer watches it", v.PullRequest.URL))
			}
		}

		_, err = fmt.Fprintf(stdout, "%s: %s\n", head, strings.Join(did, "; "))

		return err
	})
}

// tasksAre is "task ID is " and one, or "tasks ID, ID are " and many.
func tasksAre(ids []string, one, many string) string {
	if len(ids) == 1 {
		return "task " + ids[0] + " is " + one
	}

	return "tasks " + strings.Join(ids, ", ") + " are " + many
}

// batchRun starts a draft batch once something drives it, prints the events of
// each of its tasks in turn until the batch needs a person or every task is
// verified, then the batch and which of the two it is. Its own scheduler admits
// only the batch's tasks and looks at no pull request: the look before each
// publish is the guard, and the watch is cavu serve's.
func batchRun(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return onID(ctx, "batch", newVerbFlags(batchRunUsage, stderr), args, func(a *app, id int64) error {
		l := a.actions()

		b, st, err := batchState(ctx, a.store, id)
		if err != nil {
			return err
		}

		if b.EndedAt != nil || st.Complete {
			return batchEnded(ctx, stdout, l, id)
		}

		// The batch's list as it is at each call, so a task that joins it while it runs is admitted.
		only := func(t store.Task) bool {
			place, err := a.store.TaskBatch(ctx, t.ID)

			return err == nil && place.BatchID == id
		}

		err = a.drivenWith(ctx, &engine.Scheduler{Only: only, NoLooks: true}, func(ctx context.Context) error {
			if b.StartedAt == nil {
				err := fromVersion(ctx, a, id, "run", func(b store.Batch) error { return l.StartBatch(ctx, id, b.Version) })
				if err != nil {
					return err
				}
			}

			// From the task current now: those before it are verified already.
			return followBatch(ctx, l, id, st.Current, stdout)
		})

		if ctx.Err() != nil {
			if err != nil && !errors.Is(err, context.Canceled) {
				fmt.Fprintf(stderr, "cavu: %v\n", err)
			}

			if a.held != nil { // this verb held the lock, so it drove the batch itself
				fmt.Fprintf(stderr, "interrupted; cavu batch run %d carries on where this run stopped\n", id)
			} else {
				fmt.Fprintf(stderr, "interrupted; the server carries on with batch %d\n", id)
			}

			return exitError{code: 130}
		}

		if err != nil {
			return err
		}

		return batchEnded(ctx, stdout, l, id)
	})
}

// batchState reads the batch and what its tasks' facts add up to.
func batchState(ctx context.Context, s engine.Store, id int64) (store.Batch, engine.BatchState, error) {
	b, err := s.Batch(ctx, id)
	if err != nil {
		return b, engine.BatchState{}, err
	}

	facts := make([]engine.Facts, len(b.Tasks))

	for i, task := range b.Tasks {
		if facts[i], err = factsOf(ctx, s, task); err != nil {
			return b, engine.BatchState{}, err
		}
	}

	return b, engine.BatchStateOf(b, facts), nil
}

// factsOf is what the task's events add up to.
func factsOf(ctx context.Context, s engine.Store, task int64) (engine.Facts, error) {
	events, err := s.EventsOmitting(ctx, task, engine.ProgressTypes...)
	if err != nil {
		return engine.Facts{}, fmt.Errorf("task %d: %w", task, err)
	}

	return engine.Reduce(events), nil
}

// followBatch prints the events of each task of the batch in turn as follow
// prints a task's, from the one at the place from, with a line when the batch
// moves to its next task, and each wait's reason once, until the current task
// needs a person, no task is left to verify or the batch has ended.
func followBatch(ctx context.Context, l *engine.Loop, id int64, from int, w io.Writer) error {
	var (
		pauses engine.Pauses
		place  = from // the place in the batch of the task followed
		task   int64  // the task followed, 0 before the first
		after  int64
		waited string
	)

	l.Paused = pauses.Of

	tick := time.NewTicker(pollEvery)
	defer tick.Stop()

	for {
		if err := pauses.Read(ctx, l.Store); err != nil {
			return err
		}

		b, st, err := batchState(ctx, l.Store, id)
		if err != nil {
			return err
		}

		var snap engine.Snapshot
		if st.Current >= 0 {
			if snap, err = l.Snapshot(ctx, b.Tasks[st.Current]); err != nil {
				return err
			}
		}

		// Read after the batch and the snapshot, so the events they rest on are all printed.
		if task != 0 {
			if after, err = printSince(ctx, l.Store, task, after, w); err != nil {
				return err
			}
		}

		// Each task the batch moved to since, in turn, the current one last. The
		// tasks before the current one are verified and keep their places.
		last := st.Current
		if last < 0 {
			last = len(b.Tasks) - 1
		}

		for i := max(place, 0); i <= last; i++ {
			if i == place && b.Tasks[i] == task {
				continue
			}

			t, err := l.Store.Task(ctx, b.Tasks[i])
			if err != nil {
				return err
			}

			fmt.Fprintf(w, "Task %d of %d: %s\n", i+1, len(b.Tasks), t.Title)

			place, task, waited = i, t.ID, ""
			if after, err = printSince(ctx, l.Store, task, 0, w); err != nil {
				return err
			}
		}

		if b.EndedAt != nil || st.Current < 0 {
			return nil
		}

		if engine.NeedsYou(snap) {
			return nil
		}

		switch act := engine.Decide(snap); {
		case act.Kind != engine.KindWait:
			waited = ""
		case waitText(act.Why, act.Until) != waited:
			waited = waitText(act.Why, act.Until)
			fmt.Fprintf(w, "%s wait %s\n", snap.Now.Format(time.TimeOnly), waited)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// batchEnded prints the batch as batch show does where batch run ends, and
// which end it is: every task verified, whose pull request cavu serve takes on
// from there, or the task that needs a person, with its stop, the verbs that
// clear it and the batch's own verbs it can take. A stopped or cancelled batch
// exits 3.
func batchEnded(ctx context.Context, w io.Writer, l *engine.Loop, id int64) error {
	v, err := l.BatchView(ctx, id, nil)
	if err != nil {
		return err
	}

	printBatch(w, v)

	switch {
	case v.Status == engine.StatusDone || v.Status == engine.StatusCancelled:
	case v.Complete && v.PullRequest != nil:
		fmt.Fprintf(w, "Every task is verified, in pull request %s\n", v.PullRequest.URL)
		fmt.Fprint(w, "cavu serve watches the pull request from here: it marks it ready, runs its fixes and records its merge. batch run does none of these")

		if !v.PullRequest.Ready {
			fmt.Fprint(w, ", so the pull request stays a draft until cavu serve runs")
		}

		fmt.Fprintln(w, ".")
	case v.NeedsTask != nil:
		tv, err := l.View(ctx, *v.NeedsTask, nil)
		if err != nil {
			return err
		}

		printStop(w, tv)

		if verb := clearing(v.Needs, *v.NeedsTask); verb != "" {
			skip, end := waysOut(v.Can, id)
			fmt.Fprintf(w, "Task %d of %d needs you: run %s%s, then cavu batch run %d%s.\n", *v.NeedsPosition, v.Size, verb, skip, id, end)
		}
	}

	if v.Status == engine.StatusBlocked || v.Status == engine.StatusCancelled {
		return exitError{code: 3}
	}

	return nil
}

// waysOut names the batch's own verbs can allows: a skip, after which batch run
// carries on, and a finish or a cancel, after which it has nothing to run.
func waysOut(can engine.BatchCan, id int64) (skip, end string) {
	if can.Skip {
		skip = fmt.Sprintf(" or cavu batch skip %d", id)
	}

	var ends []string

	if can.Finish {
		ends = append(ends, fmt.Sprintf("cavu batch finish %d", id))
	}

	if can.Cancel {
		ends = append(ends, fmt.Sprintf("cavu batch cancel %d", id))
	}

	if len(ends) > 0 {
		end = "; or " + strings.Join(ends, " or ")
	}

	return skip, end
}

// clearing is the verb that clears a task's need of a person, "" for a need no verb clears.
func clearing(need string, taskID int64) string {
	switch need {
	case engine.ClearAnswer:
		return fmt.Sprintf("cavu task answer %d < FILE", taskID)
	case engine.ClearRetry:
		return fmt.Sprintf("cavu task retry %d", taskID)
	}

	return ""
}
