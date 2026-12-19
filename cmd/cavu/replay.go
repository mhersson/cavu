package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/replay"
	"github.com/mhersson/cavu/internal/store"
)

func init() {
	commands["replay"] = command{
		summary: "replay --name NAME: re-run the marked tasks under a configuration and compare with the last replay",
		run: func(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer) error {
			return runReplay(ctx, args, stdout, stderr)
		},
	}
}

const replayUsage = "cavu replay --name NAME [--harness HARNESS] [--model ID] [--effort LEVEL] [--no-continuations] [--no-verify-fix] [--no-readiness] [--no-review] [--web-tools] [--image TAG] [--data-dir DIR]"

func runReplay(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := newVerbFlags(replayUsage, stderr)
	name := f.String("name", "", "the replay's name (required)")
	harness := f.String("harness", "", "the agent harness for this replay only (changing it requires --model)")
	model := f.String("model", "", "the work model for the replay")
	effort := f.String("effort", "", "the work effort for the replay")
	noContinuations := f.Bool("no-continuations", false, "turn the continuations switch off")
	noVerifyFix := f.Bool("no-verify-fix", false, "turn the verify_fix switch off")
	noReadiness := f.Bool("no-readiness", false, "turn the readiness switch off")
	noReview := f.Bool("no-review", false, "turn the review switch off")
	webTools := f.Bool("web-tools", false, "turn the web_tools switch on")
	image := f.String("image", "", "an unchecked sandbox image for a Claude Code replay")

	if _, err := f.parse(args, 0); err != nil {
		return err
	}

	if *name == "" || f.given()["harness"] && *harness == "" {
		return f.usageError()
	}

	cfg := replay.Config{Name: *name, Harness: *harness, Model: *model, Effort: *effort}
	if *noContinuations {
		cfg.Continuations = new(bool)
	}

	if *noVerifyFix {
		cfg.VerifyFix = new(bool)
	}

	if *noReadiness {
		cfg.Readiness = new(bool)
	}

	if *noReview {
		cfg.Review = new(bool)
	}

	if *webTools {
		cfg.WebTools = new(bool)
		*cfg.WebTools = true
	}

	a, err := f.open(ctx)
	if err != nil {
		return err
	}
	defer a.close()

	a.image = *image

	l := a.actions()

	var r store.Replay

	err = cfg.CheckHarness(ctx, l)
	if err == nil {
		err = a.driven(ctx, func(t store.Task) bool { return t.ReplayID != 0 }, func(ctx context.Context) error {
			if a.held == nil && a.image != "" { // a server drives, under the lock it holds
				return errors.New("a cavu server drives the replay on its own image; replay without --image")
			}

			var err error

			r, err = replay.Run(ctx, a.store, l, cfg, func(ctx context.Context, id int64) (engine.Status, error) {
				return rest(ctx, l, id, stdout)
			}, stdout)

			return err
		})
	}

	if errors.Is(err, replay.ErrNoReferenceTasks) {
		_, err = fmt.Fprintln(stdout, "no task is marked for replay with a base commit: mark one that has run with cavu task mark ID")

		return err
	}

	if ctx.Err() != nil {
		fmt.Fprintf(stderr, "interrupted; replay %q is left unended and is no comparison base\n", *name)

		return exitError{code: 130}
	}

	if err != nil {
		return err
	}

	return printReplay(ctx, a.store, r, stdout)
}

// rest waits until the task rests, saying on out why it waits, and returns its status.
func rest(ctx context.Context, l *engine.Loop, taskID int64, out io.Writer) (engine.Status, error) {
	if err := follow(ctx, l, taskID, io.Discard, out); err != nil {
		return "", err
	}

	snap, err := l.Snapshot(ctx, taskID)
	if err != nil {
		return "", err
	}

	return engine.StatusOf(snap.Facts), nil
}

var replayColumns = [...]string{
	"VERIFY", "STOP", "ASKED", "UNANSWERED", "REVIEW", "FINDINGS/OPEN", "TURNS BY HARNESS",
	"TOKENS", "COST (ESTIMATE)", "DURATION", "ACTIVE",
}

func printReplay(ctx context.Context, s *store.Store, r store.Replay, w io.Writer) error {
	now, err := s.ReplayItems(ctx, r.ID)
	if err != nil {
		return err
	}

	var before []store.ReplayItem

	prev, ok, err := s.PreviousReplay(ctx, r.ID)
	if err != nil {
		return err
	}

	if ok {
		if before, err = s.ReplayItems(ctx, prev.ID); err != nil {
			return err
		}
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)

	// run wraps terminal output in visibleWriter. Pipes keep one row per task.
	_, terminal := w.(*visibleWriter)
	if !terminal {
		fmt.Fprint(tw, "TASK\tTITLE")

		for _, column := range replayColumns {
			fmt.Fprintf(tw, "\t%s\tPREV", column)
		}

		fmt.Fprintln(tw, "\tPREV DIFF\tDIFF")
	}

	for _, row := range replay.Compare(now, before) {
		n, p := cells(row.Now), cells(row.Before)

		if terminal {
			fmt.Fprintf(tw, "\nTask %d %q\n\tCURRENT\tPREVIOUS\n", row.SourceTaskID, row.Title)

			for i, column := range replayColumns {
				if n[i] != "" || p[i] != "" {
					fmt.Fprintf(tw, "%s\t%s\t%s\n", column, n[i], p[i])
				}
			}

			printReplaySetup(tw, "Current", r.Name, row.Now)
			printReplaySetup(tw, "Previous", prev.Name, row.Before)

			continue
		}

		fmt.Fprintf(tw, "%d\t%s", row.SourceTaskID, row.Title)

		for i := range n {
			fmt.Fprintf(tw, "\t%s\t%s", n[i], p[i])
		}

		fmt.Fprintf(tw, "\t%s\t%s\n", replayDiff(row.Before), replayDiff(row.Now))
	}

	return tw.Flush()
}

func replayDiff(i *store.ReplayItem) string {
	if i == nil {
		return ""
	}

	return i.DiffPath
}

func printReplaySetup(w io.Writer, side, name string, i *store.ReplayItem) {
	if i == nil {
		return
	}

	fmt.Fprintf(w, "%s %q\n", side, name)

	if i.Harness != "" {
		fmt.Fprintf(w, "  %s %s (%s)\n", i.Harness, cmp.Or(strings.Join(i.Versions, ", "), "version unavailable"), i.Mode)
		fmt.Fprintf(w, "  Work %s, review %s, strong %s\n",
			roleText(i.Model, i.Effort), roleText(i.ReviewModel, i.ReviewEffort), roleText(i.StrongModel, i.StrongEffort))

		var on, off []string

		for k, v := range i.Switches {
			if v {
				on = append(on, k)
			} else {
				off = append(off, k)
			}
		}

		slices.Sort(on)
		slices.Sort(off)
		fmt.Fprintf(w, "  On   %s\n  Off  %s\n", cmp.Or(strings.Join(on, ", "), "-"), cmp.Or(strings.Join(off, ", "), "-"))
	}

	fmt.Fprintf(w, "  Image  %s\n  Diff   %s\n", cmp.Or(i.Image, "-"), cmp.Or(i.DiffPath, "-"))
}

// Missing measurements on older replays stay blank, including unanswered
// questions since the replay may have answered some but not all of them.
func cells(i *store.ReplayItem) [len(replayColumns)]string {
	if i == nil {
		return [len(replayColumns)]string{}
	}

	turns := fmt.Sprint(i.Turns)

	var unanswered, findings, active string

	if i.Harness != "" {
		turns += " (" + i.Harness + ")"
		unanswered = fmt.Sprint(i.Unanswered)
		active = i.Active.String()

		if i.Review == engine.ReviewReviewed || i.Findings > 0 || i.OpenFindings > 0 {
			findings = fmt.Sprintf("%d/%d", i.Findings, i.OpenFindings)
		}
	}

	return [len(replayColumns)]string{
		i.Verify, i.Stop, fmt.Sprint(i.Asked), unanswered, i.Review, findings, turns, fmt.Sprint(i.Tokens),
		costText(engine.EstimateOf(i.CostEstimateUSD, i.CostMissingSessions)), i.Duration.String(), active,
	}
}
