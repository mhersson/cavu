package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
)

func init() {
	commands["batch"] = command{
		summary: "batch add | list | show | edit | start | delete: line up a project's draft tasks as a batch, read one, or change one",
		run:     runBatch,
	}
}

const (
	batchAddUsage    = "cavu batch add PROJECT --name NAME --tasks ID[,ID]... [--start] [--data-dir DIR]"
	batchListUsage   = "cavu batch list [--project PROJECT] [--data-dir DIR]"
	batchShowUsage   = "cavu batch show ID [--data-dir DIR]"
	batchEditUsage   = "cavu batch edit ID [--name NAME] [--tasks ID[,ID]...] [--data-dir DIR]"
	batchStartUsage  = "cavu batch start ID [--data-dir DIR]"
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
		case "delete":
			return batchDelete(ctx, rest, stdout, stderr)
		}
	}

	usage := strings.Join([]string{batchAddUsage, batchListUsage, batchShowUsage, batchEditUsage, batchStartUsage, batchDeleteUsage}, "\n       ")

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

	l := a.actions()

	b, err := l.CreateBatch(ctx, p.ID, *name, list)
	if err != nil {
		return err
	}

	// A start the batch cannot take makes nothing, as a task's does.
	if *start {
		if err := l.StartBatch(ctx, b.ID, b.Version); err != nil {
			return errors.Join(err, l.DeleteBatch(ctx, b.ID, b.Version))
		}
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
// in its place with its mark and a short fact, what it needs of a person and
// on which task, its pull request with how many of its tasks it holds, its
// branch, and its tasks' time and cost summed.
func printBatch(w io.Writer, v engine.BatchView) {
	fmt.Fprintf(w, "batch:   %d\nname:    %s\nproject: %s\nstatus:  %s\nversion: %d\n", v.ID, v.Name, v.Project, v.Status, v.Version)

	for i, t := range v.Tasks {
		fmt.Fprintf(w, "task:    %d %s %d %s", i+1, t.Mark, t.ID, t.Title)

		if fact := cmp.Or(t.StopReason, t.Waiting); fact != "" {
			fmt.Fprintf(w, " (%s)", fact)
		}

		fmt.Fprintln(w)
	}

	if v.NeedsTask != nil {
		fmt.Fprintf(w, "needs:   you: %s on task %d (%d of %d), since %s\n",
			v.Needs, *v.NeedsTask, *v.NeedsPosition, v.Size, v.NeedsYouSince.Local().Format(time.DateTime))
	}

	if pr := v.PullRequest; pr != nil {
		printPullRequest(w, pr)
		fmt.Fprintf(w, "holds:   %d of %d tasks\n", v.Verified, v.Size)
	}

	fmt.Fprintf(w, "branch:  %s\nduration: %s\n", v.Branch, (time.Duration(v.DurationMS) * time.Millisecond).Round(time.Second))
	printCost(w, v.CostEstimateUSD, v.CostMissingSessions)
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
