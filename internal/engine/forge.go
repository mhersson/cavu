package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/mhersson/cavu/internal/prompts"
	"github.com/mhersson/cavu/internal/store"
)

// The states of a pull request in an observation.
const (
	PROpen   = "open"
	PRMerged = "merged"
	PRClosed = "closed"
)

// The checks of a pull request's head in an observation, but those the
// project ignores: pending while any runs, else failed when any failed or was
// cancelled, else passed.
const (
	ChecksNone    = "none"
	ChecksPending = "pending"
	ChecksPassed  = "passed"
	ChecksFailed  = "failed"
)

// Observation is the task's pull request as the forge has it: the payload of
// pr_observed. Failed names the failed checks, sorted, and Comments are the
// reviewers' open requests, answered or not.
type Observation struct {
	State    string    `json:"state"`
	Draft    bool      `json:"draft"`
	Head     string    `json:"head"`
	Conflict bool      `json:"conflict"`
	Checks   string    `json:"checks"`
	Failed   []string  `json:"failed,omitempty"`
	Comments []Comment `json:"comments,omitempty"`
}

// RateLimited is the error a Runner's forge call returns while the forge
// limits its requests, until the limit lifts. Find it with errors.As into a
// *RateLimited.
type RateLimited struct{ Until time.Time }

func (e *RateLimited) Error() string { return "rate limited until " + e.Until.Format(time.RFC3339) }

// publish puts the exported change on the task's branch and, for a first
// publish, opens a draft pull request with the text CAVU writes. A task of a
// batch publishes into the batch's pull request once a task of it is verified,
// and the first opens it on the batch's branch, named after the batch. A
// rejected push stops the task and keeps the run, so a retry publishes from it
// again.
func (p *pass) publish(ctx context.Context, v view, a Action, o openRun) error {
	f := v.Facts

	pr, on := f.PR, p.taskID // the pull request the push goes into, and the task a look at it is recorded on
	if b := v.Batch; b != nil && b.State.Watcher >= 0 {
		pr, on = b.State.PR, b.Tasks[b.State.Watcher]
	}

	if pr != nil {
		if moot, err := p.lookFirst(ctx, v, a, o, pr, on); moot || err != nil {
			return err
		}
	}

	if err := p.claim(ctx, v, o, draft{PublishStarted, actorEngine, PublishStartedPayload{Why: a.Why}}); err != nil {
		return err
	}

	bundle, err := os.ReadFile(f.Export.BundlePath)
	if err != nil {
		return p.fault(ctx, o, 0, nil, fmt.Errorf("read the exported change's bundle: %w", err))
	}

	// A task of a batch keeps its section of the batch's text in the record,
	// rendered now: its run's end clears what the section is made of.
	var section string
	if v.Batch != nil {
		if section, err = batchSection(v, o); err != nil {
			return fmt.Errorf("task %d: publish: %w", p.taskID, err)
		}
	}

	// A plain task's title and text are written once, and a person may edit them
	// on the pull request; a batch's text is written again until it is complete.
	req := PublishRequest{Bundle: bundle, Head: f.Export.HeadCommit, Branch: o.cfg.Repo.Branch}

	switch b := v.Batch; {
	case pr != nil:
		req.Branch, req.Prev, req.Number = pr.Branch, pr.Head, pr.Number
	case b != nil: // the batch's first verified task opens its pull request
		req.Branch, req.Title = BranchName(b.Name), b.Name
		req.Body, err = batchText(BatchTextData{Name: b.Name, Tasks: 1, Size: len(b.Tasks), Sections: []string{section}})
	default:
		req.Title, req.Body, err = PullRequestText(pullRequestData(v, o))
	}

	if err != nil {
		return fmt.Errorf("task %d: publish: %w", p.taskID, err)
	}

	req.Title, req.Body = p.mask(req.Title), p.mask(req.Body)

	res, err := p.Runner.Publish(ctx, o.cfg, req)
	if err != nil {
		return p.fault(ctx, o, 0, nil, err)
	}

	if res.Rejected != "" {
		return p.halt(ctx, -1, o.task, &o.row, StoppedPayload{
			Reason: StopPushRejected, Explanation: withDetail("The task's branch was not pushed", p.mask(res.Rejected)),
			Action: ClearRetry, Detail: res.Rejected,
		}, nil)
	}

	pub := PublishedPayload{Branch: res.Branch, Head: res.Head, Number: res.Number, URL: res.URL, NodeID: res.NodeID, Section: section}
	if pr != nil {
		pub.Number, pub.URL, pub.NodeID = pr.Number, pr.URL, pr.NodeID
	}

	if pr == nil && v.Batch != nil {
		return p.result(ctx, o, nil, draft{Published, actorRunner, pub}, draft{Described, actorRunner, DescribedPayload{Tasks: 1}})
	}

	return p.result(ctx, o, nil, draft{Published, actorRunner, pub})
}

// lookFirst reads the pull request pr before a push onto its branch. When a
// person merged or closed it, or the branch holds a head CAVU did not push,
// the push is moot: the look is recorded on the task whose id is on, and
// Decide chooses what follows. A task that publishes into its batch's pull
// request, whose look is its watcher's, stops instead on a branch a person moved.
func (p *pass) lookFirst(ctx context.Context, v view, a Action, o openRun, pr *PRFact, on int64) (moot bool, err error) {
	cfg, err := p.forgeConfig(ctx, v.Task, o.row.ID, pr)
	if err != nil {
		return true, p.unconfigured(ctx, v, a, &o.row, err)
	}

	seen, err := p.Runner.Observe(ctx, cfg, pr.Number)
	if err != nil {
		return true, p.fault(ctx, o, 0, nil, err)
	}

	// The open run's export is CAVU's own: a publish cut after its push is
	// repeated. The push onto a batch's branch takes it only at the batch's head.
	ours := seen.Head == v.Facts.Export.HeadCommit || slices.Contains(pr.Heads, seen.Head)
	if v.Batch != nil {
		ours = seen.Head == v.Facts.Export.HeadCommit || seen.Head == pr.Head
	}

	if seen.State == PROpen && ours {
		return false, nil
	}

	if on == p.taskID {
		return true, p.write(ctx, v.LastEventID, o.row.ID, nil, draft{PRObserved, actorRunner, seen})
	}

	if err := p.record(ctx, on, draft{PRObserved, actorRunner, seen}); err != nil || seen.State != PROpen {
		return true, err
	}

	return true, p.halt(ctx, v.LastEventID, o.task, &o.row, StoppedPayload{
		Reason: StopPushRejected, Action: ClearRetry, Explanation: line(fmt.Sprintf("The branch %s of pull request %s holds commit %s, "+
			"not %s, the batch's newest. Move the branch back to commit %s and retry, or finish the batch here.",
			pr.Branch, pr.URL, shortCommit(seen.Head), shortCommit(pr.Head), shortCommit(pr.Head))),
	}, nil)
}

// record appends d to another task's events, as a result: whatever came since.
func (p *pass) record(ctx context.Context, taskID int64, d draft) error {
	ctx, cancel := recording(ctx)
	defer cancel()

	events, err := p.events(taskID, 0, d)
	if err != nil {
		return err
	}

	if _, err := p.Store.Append(ctx, taskID, -1, events, nil); err != nil {
		return fmt.Errorf("task %d: append %s: %w", taskID, d.typ, err)
	}

	return nil
}

// A wait can end on another task's action. Keep the wait visible to followers
// while the scheduler also looks for a merge, close or change of head.
func (s Snapshot) watches(a Action) bool {
	return a.Kind == KindWatch || a.Kind == KindWait && s.Facts.PR != nil && (s.Batch == nil || !s.Batch.State.over())
}

// Observe reads the task's pull request when watching or waiting, and records
// what it saw when that differs from the last record or is the first look
// since the head's publish, CAVU's ready-marking or a person's action, which
// the watch waits for. fast reports that the next look should come soon: no
// stop is open, and the checks run, or none has started on a project with CI
// and the grace has not passed. A runner error, a rate limit among them, is
// returned as it is and records nothing.
func (l *Loop) Observe(ctx context.Context, taskID int64) (fast bool, err error) {
	s, _, err := l.snapshot(ctx, taskID, nil)
	if err != nil {
		return false, err
	}

	if !s.watches(Decide(s)) {
		return false, nil
	}

	// A stop in a fix run keeps the run open, and its pull request is watched.
	pr, runID := s.Facts.PR, int64(0)
	if s.Facts.RunOpen {
		runID = s.Facts.LastRun
	}

	c, err := l.forgeConfig(ctx, s.Task, runID, pr)
	if err != nil {
		return false, fmt.Errorf("task %d: %w", taskID, err)
	}

	o, err := l.Runner.Observe(ctx, c, pr.Number)
	if err != nil {
		return false, err
	}

	p, err := l.newPass(ctx, taskID)
	if err != nil {
		return false, err
	}

	// Compared as the record holds it: masked, a secret in a comment would differ at every look.
	raw, err := p.encode(o)
	if err != nil {
		return false, fmt.Errorf("task %d: encode %s: %w", taskID, PRObserved, err)
	}

	seen := decode[Observation](raw)
	if !pr.Looked || !reflect.DeepEqual(seen, *pr.Seen) {
		// A person's action recorded since the snapshot wins, and the next look sees the pull request again.
		err := p.write(ctx, s.LastEventID, runID, nil, draft{PRObserved, actorRunner, seen})
		if err != nil && !errors.Is(err, store.ErrConflict) {
			return false, err
		}
	}

	// Under a stop only a merge or a close counts, as for a batch that is not
	// complete, and a project without CI waits for no check.
	due := o.Checks == ChecksPending || o.Checks == ChecksNone && !s.Watch.NoCI && s.Now.Before(pr.Since.Add(checksGrace))

	return due && s.Facts.OpenStop == nil && (s.Batch == nil || s.Batch.State.Complete), nil
}

// ready marks the task's pull request ready for review. It runs with no run
// open, so its events carry none and a fault of it stops the task with no run.
func (p *pass) ready(ctx context.Context, v view, a Action) error {
	pr := v.Facts.PR

	cfg, err := p.forgeConfig(ctx, v.Task, 0, pr)
	if err != nil {
		return p.unconfigured(ctx, v, a, nil, err)
	}

	o := openRun{task: v.Task, cfg: cfg}

	if err := p.claim(ctx, v, o, draft{ReadyStarted, actorEngine, ReadyStartedPayload{Why: a.Why}}); err != nil {
		return err
	}

	if err := p.Runner.Ready(ctx, o.cfg, pr.NodeID); err != nil {
		return p.fault(ctx, o, 0, nil, err)
	}

	return p.result(ctx, o, nil, draft{PRReady, actorRunner, struct{}{}})
}

// reply answers the reviewers with one comment on the task's pull request:
// what the follow-up run's newest session said, and whether it moved the head.
func (p *pass) reply(ctx context.Context, v view, a Action) error {
	f := v.Facts

	cfg, err := p.forgeConfig(ctx, v.Task, v.run.ID, f.PR)
	if err != nil {
		return p.unconfigured(ctx, v, a, &v.run, err)
	}

	o := openRun{task: v.Task, row: v.run, cfg: cfg}

	// Decide replies only after an ended session; in a fix run its Changed says the head moved.
	d := prompts.ReplyData{TaskID: v.Task.ID, Summary: f.Session.Summary, Changed: f.Session.Changed}
	if v.Batch != nil {
		d.Batch = v.Batch.Name
	}

	body, err := prompts.Render(prompts.Reply, d)
	if err != nil {
		return fmt.Errorf("task %d: reply: %w", p.taskID, err)
	}

	if err := p.claim(ctx, v, o, draft{ReplyStarted, actorEngine, ReplyStartedPayload{Why: a.Why}}); err != nil {
		return err
	}

	if err := p.Runner.Reply(ctx, o.cfg, f.PR.Number, p.mask(body)); err != nil {
		return p.fault(ctx, o, 0, nil, err)
	}

	return p.result(ctx, o, nil, draft{Replied, actorRunner, struct{}{}})
}

// describe writes the text of the batch's pull request as its newest verified
// task, from the record alone. It runs with no run open, as a ready-marking does.
func (p *pass) describe(ctx context.Context, v view, a Action) error {
	body, covers, err := v.Batch.text()
	if err != nil {
		return fmt.Errorf("task %d: describe: %w", p.taskID, err)
	}

	pr := v.Facts.PR

	cfg, err := p.forgeConfig(ctx, v.Task, 0, pr)
	if err != nil {
		return p.unconfigured(ctx, v, a, nil, err)
	}

	o := openRun{task: v.Task, cfg: cfg}

	if err := p.claim(ctx, v, o, draft{DescribeStarted, actorEngine, DescribeStartedPayload{Why: a.Why}}); err != nil {
		return err
	}

	if err := p.Runner.Describe(ctx, o.cfg, pr.Number, p.mask(body)); err != nil {
		return p.fault(ctx, o, 0, nil, err)
	}

	return p.result(ctx, o, nil, draft{Described, actorRunner, covers})
}

// pullRequestData is what the text of the task's pull request says, from the
// record alone, so a retried publish writes the same.
func pullRequestData(v view, o openRun) PullRequestData {
	// Decide publishes only an export, which follows an ended session.
	f, s := v.Facts, v.Facts.Session

	return PullRequestData{
		TaskID: v.Task.ID, TaskTitle: v.Task.Title, TaskBody: v.Task.Body,
		Title: s.Title, Summary: s.Summary, WhereToLook: s.WhereToLook, Assumptions: f.Assumptions, Flagged: f.Export.Flagged,
		VerifyCommand: f.VerifyCommand, VerifyWaived: f.Verify == ResultWaived,
		ReadinessOff: !v.Switches.Readiness, ReviewOff: !v.Switches.Review,
		ReviewFailed: f.Review.Failed, Open: f.Review.Open, Minor: f.Review.Minor,
		Model: o.cfg.Agent.Model, Effort: o.cfg.Agent.Effort,
		Duration: untilExport(v.events),
	}
}

// untilExport is the time from the task's start to its newest export.
func untilExport(events []store.Event) time.Duration {
	i := len(events)
	for i > 0 && events[i-1].Type != Exported {
		i--
	}

	_, d := TurnsAndDuration(events[:i])

	return d
}

// The bounds of a batch's pull request text, in bytes, which are never fewer
// than its characters: each task's section, and the whole, well under the
// 65,536 characters past which GitHub is known to refuse a text.
const (
	maxSection = 6000
	maxText    = 50000
)

// cutLine ends a section cut for length.
const cutLine = "\n\n*CAVU cut the rest of this section for its length.*"

// BatchSectionData is what a task's section of its batch's text says: its
// place in the batch, and of what a plain task's pull request text says the
// task's title and id, the session's account of the change and the checks.
type BatchSectionData struct {
	Position int
	PullRequestData
}

// BatchTextData is what the text of a batch's pull request says: the batch's
// name, that it holds its first Tasks of Size tasks, whether the batch is
// complete, and those tasks' sections in order.
type BatchTextData struct {
	Name        string
	Tasks, Size int
	Complete    bool
	Sections    []string
}

// batchSection renders the task's section of its batch's text, cut to maxSection.
func batchSection(v view, o openRun) (string, error) {
	s, err := prompts.Render(prompts.BatchSection, BatchSectionData{Position: v.Batch.Position, PullRequestData: pullRequestData(v, o)})

	return cut(strings.TrimSpace(s), maxSection), err
}

// text is the text of the batch's pull request from its row and its verified
// tasks' sections alone, and what it covers.
func (b *BatchFact) text() (string, DescribedPayload, error) {
	covers := DescribedPayload{Tasks: b.State.Watcher + 1, Complete: b.State.Complete}
	d := BatchTextData{Name: b.Name, Tasks: covers.Tasks, Size: len(b.Tasks), Complete: covers.Complete}

	for _, f := range b.Facts[:covers.Tasks] {
		d.Sections = append(d.Sections, f.Section)
	}

	body, err := batchText(d)

	return body, covers, err
}

// batchText renders the text of a batch's pull request. When its sections
// would take it past maxText, the longest are cut to one length, the most at
// which the whole fits.
func batchText(d BatchTextData) (string, error) {
	body, err := prompts.Render(prompts.BatchPullRequest, d)
	if err != nil || len(body) <= maxText {
		return body, err
	}

	room := maxText - len(body)
	for _, s := range d.Sections {
		room += len(s)
	}

	d.Sections = fit(d.Sections, room)

	return prompts.Render(prompts.BatchPullRequest, d)
}

// fit cuts the longest sections to one length, the most at which all of them
// take at most room bytes.
func fit(sections []string, room int) []string {
	lens := make([]int, len(sections))
	for i, s := range sections {
		lens[i] = len(s)
	}

	slices.Sort(lens)

	level := 0

	for i, n := range lens {
		if left := len(lens) - i; n*left > room {
			level = room / left

			break
		}

		room, level = room-n, n
	}

	out := make([]string, len(sections))
	for i, s := range sections {
		out[i] = cut(s, level)
	}

	return out
}

// cut keeps text that fits in n bytes, and else cuts it so that with cutLine
// after it, it does.
func cut(text string, n int) string {
	if len(text) <= n {
		return text
	}

	return clip(text, max(0, n-len(cutLine))) + cutLine
}
