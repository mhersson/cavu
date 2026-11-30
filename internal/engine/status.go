package engine

import (
	"cmp"
	"slices"
	"time"

	"github.com/mhersson/cavu/internal/store"
)

// Status is where a task stands, as a person sees it.
type Status string

// The status scale.
const (
	StatusDraft     Status = "draft"
	StatusQueued    Status = "queued"
	StatusRunning   Status = "running"
	StatusBlocked   Status = "blocked"
	StatusInReview  Status = "in_review"
	StatusDone      Status = "done"
	StatusCancelled Status = "cancelled"
)

// StatusOf derives a task's status from its facts.
func StatusOf(f Facts) Status {
	switch {
	case f.Cancelled:
		return StatusCancelled
	case !f.Started:
		return StatusDraft
	case f.Merged:
		return StatusDone
	case f.OpenStop != nil:
		return StatusBlocked
	case f.Exported, f.PR != nil && !f.RunOpen:
		return StatusInReview
	case !f.RunOpen:
		return StatusQueued
	default:
		return StatusRunning
	}
}

// The ways a task needs a person that no stop's action names.
const (
	NeedsReview = "review" // its pull request is ready
	NeedsTake   = "take"   // its change was exported and no publish carried it out
)

// NeedsYou reports whether a task waits for a person: a stop that only a person
// clears or a fault past its retries, a ready pull request, a change no
// publish carried out, or an imported issue that the screen flagged or that
// its screens could not judge. It reads facts and caps and chooses nothing.
func NeedsYou(s Snapshot) bool {
	way, _ := Needs(s)

	return way != ""
}

// Needs says in what way a task waits for a person and since when, as NeedsYou
// reads it: the stop's action (ClearAnswer or ClearRetry), NeedsReview,
// NeedsTake, NeedsFlagged or NeedsScreen, else "" and the zero time. A ready
// pull request waits since the later of its newest look and the end of the
// newest run, which may only have replied to reviewers and so made it ready
// with no new look.
func Needs(s Snapshot) (string, time.Time) {
	f := s.Facts

	switch StatusOf(f) {
	case StatusDraft:
		if im := f.Import; im != nil {
			switch {
			case im.State == ImportFlagged:
				return NeedsFlagged, im.FlaggedAt
			case im.State == ImportScreening && !im.Screening && im.Failures >= MaxScreenFailures:
				return NeedsScreen, im.FailedAt
			}
		}
	case StatusBlocked:
		// Decide retries no fault of a verified task of a batch once a later task
		// is verified: that task's text covers its own.
		b := s.Batch
		retried := f.retriesFault(s.Caps) && (b == nil || !f.Verified || f.RunOpen || b.State.Watcher == b.Position-1)

		if f.OpenStop.Action != ClearNone && !retried {
			return f.OpenStop.Action, f.OpenStop.At
		}
	case StatusInReview:
		// A task of a batch in review publishes into its batch's pull request or
		// rests; only the watcher of a complete batch holds that pull request's need.
		if b := s.Batch; b != nil && (!b.State.Complete || b.State.Watcher != b.Position-1) {
			break
		}

		if f.PR == nil {
			if !f.RunOpen && s.Task.ReplayID == 0 {
				return NeedsTake, f.RunEndedAt
			}
		} else if PullRequestOf(f, s.Watch.NoCI).Ready {
			return NeedsReview, laterOf(f.PR.SeenAt, f.RunEndedAt)
		}
	}

	return "", time.Time{}
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}

	return a
}

// PullRequest is a task's pull request as a person sees it.
type PullRequest struct {
	Number int      `json:"number"`
	URL    string   `json:"url"`
	Branch string   `json:"branch"`
	Head   string   `json:"head"`   // the pull request's head as CAVU has it
	State  string   `json:"state"`  // PROpen, PRMerged or PRClosed as the newest look has it; PROpen before any look
	Ready  bool     `json:"ready"`  // open, no draft, checks passed (or none, with no CI), and the task waits for a person, not for a follow-up run
	Checks string   `json:"checks"` // a Checks* value of the head; "" until a look showed it
	Failed []string `json:"failed_checks"`
}

// PullRequestOf reads the task's pull request, nil before its first publish.
// The checks are those of its own head: until a look shows that head, as
// between a publish and the first look at it or when the newest look shows
// another commit, they are not read yet. Ready also needs a task that waits
// for a person: no run or stop open, neither merged nor cancelled, and no
// request of a reviewer waiting for a follow-up run.
func PullRequestOf(f Facts, noCI bool) *PullRequest {
	pr := f.PR
	if pr == nil {
		return nil
	}

	v := &PullRequest{Number: pr.Number, URL: pr.URL, Branch: pr.Branch, Head: pr.Head, State: PROpen}

	seen := pr.Seen
	if seen == nil {
		return v
	}

	v.State = seen.State

	if seen.Head == pr.Head {
		v.Checks, v.Failed = seen.Checks, seen.Failed
		v.Ready = !f.RunOpen && f.OpenStop == nil && !f.Merged && !f.Cancelled &&
			seen.State == PROpen && !seen.Draft && len(unanswered(pr)) == 0 && (seen.Checks == ChecksPassed || seen.Checks == ChecksNone && noCI)
	}

	return v
}

// ChangeOf is the change a task shows: the export CAVU published last whenever
// the task has a pull request, a fix run in the middle of its work included,
// else the newest export, else nil.
func ChangeOf(f Facts) *ExportedPayload {
	switch {
	case f.PR != nil:
		return &f.PR.Export
	case f.Exported:
		return &f.Export
	default:
		return nil
	}
}

// BatchFact is a task's batch as a snapshot holds it: its row, its tasks'
// facts in order, the task's own as the snapshot read them, and its state.
type BatchFact struct {
	store.Batch

	Position int // the task's, from 1
	Facts    []Facts
	State    BatchState

	last []int64 // each task's newest event id, which its facts cover
}

// BatchState is what a batch's row and its tasks' facts add up to.
type BatchState struct {
	Verified []bool   // per task, in the batch's order
	Current  int      // the index of the first task never verified; -1 once the batch is complete
	Complete bool     // a started batch with no task left to verify, or one finished early; for good
	Watcher  int      // the index of the newest verified task, -1 before the first
	PR       *PRFact  // the batch's pull request, its head the watcher's; nil before the first publish
	Heads    []string // every head its tasks published or took back
	Status   Status

	Described DescribedPayload // what the text CAVU recorded last on the batch's pull request covers
}

// over reports a batch that is done or cancelled.
func (s BatchState) over() bool { return s.Status == StatusDone || s.Status == StatusCancelled }

// textDue reports whether the text recorded last on the batch's pull request
// covers fewer tasks than are verified, or does not say the batch is complete
// once it is. Once it says so, none is due again: a person may edit it from there.
func (s BatchState) textDue() bool {
	d := s.Described

	return s.Watcher >= 0 && !s.over() && !d.Complete && (d.Tasks < s.Watcher+1 || s.Complete)
}

// needlessHome reports whether the batch's task at i is verified and keeps a
// home that no session of it needs once a later task is verified.
func (b *BatchFact) needlessHome(i int) bool {
	f := b.Facts[i]

	return f.Verified && f.Home && b.State.Watcher > i
}

// wakes reports whether the batch's resting task at i has a step that no
// event of its own brings: a needless home, or as the newest verified task
// with no stop open, the batch's text, due once a row's change completes the batch.
func (b *BatchFact) wakes(i int) bool {
	return b.needlessHome(i) || i == b.State.Watcher && b.Facts[i].OpenStop == nil && b.State.textDue()
}

// held is the index of the newest task whose change the merge of the batch's
// pull request holds, -1 for a batch that is not done: the newest whose heads
// hold the head the merge's look showed, or for a head no task pushed, as a
// person's commit on top, the newest verified task.
func (b *BatchFact) held() int {
	if b.State.Status != StatusDone {
		return -1
	}

	var head string
	for _, f := range b.Facts {
		head = cmp.Or(head, f.MergedHead)
	}

	for i, f := range slices.Backward(b.Facts) {
		if f.PR != nil && slices.Contains(f.PR.Heads, head) {
			return i
		}
	}

	return b.State.Watcher
}

// BatchStateOf derives a batch's state from its row and its tasks' facts, one
// per task in b.Tasks' order. It reads nothing but its arguments.
func BatchStateOf(b store.Batch, facts []Facts) BatchState {
	s := BatchState{Verified: make([]bool, len(facts)), Current: -1, Watcher: -1}
	merged, closed := false, false

	var newest int64 // the event that recorded s.Described

	for i, f := range facts {
		s.Verified[i] = f.Verified

		switch {
		case f.Verified:
			s.Watcher = i
		case s.Current < 0:
			s.Current = i
		}

		if f.PR != nil {
			s.Heads = append(s.Heads, f.PR.Heads...)
		}

		merged, closed = merged || f.Merged || f.MergedHead != "", closed || f.Cancelled

		// The text recorded last is the one on the pull request, though an older
		// task's write may land after a newer one's.
		if f.DescribedEventID > newest {
			newest, s.Described = f.DescribedEventID, f.Described
		}
	}

	if b.StartedAt != nil && (s.Current < 0 || b.FinishedAt != nil) {
		s.Complete, s.Current = true, -1
	}

	// The watcher's pull request is the batch's; before any task is verified, the
	// first that published has it.
	for i, f := range facts {
		if f.PR != nil && (s.Watcher < 0 || i == s.Watcher) {
			pr := *f.PR
			s.PR = &pr

			break
		}
	}

	switch {
	case b.StartedAt == nil:
		s.Status = StatusDraft
	case b.CancelledAt != nil:
		s.Status = StatusCancelled
	case merged:
		s.Status = StatusDone
	case closed: // a close the batch has not yet settled
		s.Status = StatusCancelled
	case !s.Complete && facts[s.Current].OpenStop != nil:
		s.Status = StatusBlocked
	case !s.Complete:
		s.Status = StatusRunning
	case s.Watcher >= 0:
		s.Status = StatusOf(facts[s.Watcher])
	default: // a started batch with no task left in it
		s.Status = StatusCancelled
	}

	return s
}
