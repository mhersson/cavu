package engine

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/mhersson/cavu/internal/store"
)

// Facts is what a task's events add up to.
type Facts struct {
	Selection                  *Selection // fixed by the first run until the task returns to draft
	Started, Cancelled, Merged bool
	RestorePending             bool      // the cancelled run still has resources to release
	OpenStop                   *StopFact // newest stop with no human action, claim or merge seen after it
	RunOpen                    bool
	LastRun                    int64    // the task's newest run, open or ended
	Home                       bool     // the newest run ended and kept the task's home, which is still there; never while a run is open
	Prepared                   bool     // in the open run
	Ecosystems                 []string // of the open run's prepare, which Work, Verify and Export run with
	PrepareFailure             *PrepareFailure
	SessionID                  string       // the task's session, which a fix run goes on with; "" until a run that is no fix run starts one
	Session                    *SessionFact // newest ended session in the open run; nil if none, if a human action other than a retry that is no resume came after it, or while a newer session is pending
	Verify                     string       // result for the newest ended session; "" while a session or a verify is pending
	Exported                   bool
	Export                     ExportedPayload // of the newest export, meaningful when Exported
	Replied                    bool            // the open run answered on the pull request
	Resumed                    *Resume         // a human retry or answer after a stop, other than a retry that is no resume, not yet followed by a finished session or prepare, or by a new run when it came from environment
	LastVerifyOutput           string          // of the newest verify_ended, for the next fix prompt
	Continuations, VerifyFixes int             // session starts marked automatic, per mode, since the last human action
	CIFixes, CommentRuns       int             // runs started on the pull request's failed checks and on its reviewers' requests, since the last human action
	ReviewFixes                int             // automatic fix_review session starts since the last human action
	Faults                     int             // sandbox stops and failed endpoints since the last human action
	UsageChecks                int             // checks without a reset since the last success or human action
	Turns                      int             // of sessions and reviews since the last human action
	SessionTime                time.Duration   // recorded session and review time since the last human action
	ActiveTime                 time.Duration   // lifetime session and review time, including interrupted attempts
	CostMissing                int             // sessions, reviews and screens without a cost, including interrupted attempts
	LastHumanEventID           int64           // the newest human action's event; the task's spend counts the usage after it
	Review                     ReviewFact
	Role                       string                // of the task's session, strong after a fresh fix session; "" means work
	Answers                    []string              // every answer a person gave on the task
	Assumptions                []string              // of the open run's sessions
	PR                         *PRFact               // the task's pull request, nil before its first publish
	RunReason                  string                // of the newest run, kept past its end so a retry after its failed prepare starts its like
	RunRequests                []string              // of the newest run, kept past its end: the ids of the requests a comments run was given
	RunHead                    string                // of the open run: the pull request's head a fix run starts from
	VerifyCommand              string                // of the newest verify_ended in the open run
	RunEndedAt                 time.Time             // of the newest run_ended
	Verified                   bool                  // a run ended after it published its export; kept until a restore
	BatchRun                   bool                  // a run started while the task was in a batch, whose base commit it set up at
	StartCommit                string                // what the task's first run recorded as its start commit, which every later run keeps
	Section                    string                // a task of a batch's own part of the batch's text, from its newest publish
	Described                  DescribedPayload      // what the newest text CAVU wrote on its batch's pull request from this task covers
	DescribedEventID           int64                 // the event that recorded Described, 0 for none
	MergedHead                 string                // the head a look that saw the pull request merged showed
	Cancel                     HumanCancelledPayload // a cancel through a batch, the engine's or a person's: its batch and why; empty for a cancel of the task alone
	Import                     *ImportFact           // the issue the task was imported from and its screen; nil for a task a person or an agent filed

	inBatch  bool // the task joined a batch it has not left
	unpriced bool // the current action already counted its first admission

	pauseAborts     int
	retryAfterPause time.Time

	threads     map[string]string // Codex thread by engine session
	worker      string            // the worker a PR follow-up returns to, even after a fresh strong fix
	pending     *pendingPrompt
	unconfirmed *pendingPrompt
	retryWork   *WorkRequest // retry an unsent prompt or an unfinished read-only check
}

// An interrupted prompt keeps its input and identity through successive claims.
// A new claim has a fresh request sequence and the remaining task allowance.
type pendingPrompt struct {
	claim    InferenceClaim
	request  WorkRequest
	admitted bool
	replaced bool
}

// StopFact is the open stop.
type StopFact struct {
	Reason, Explanation string
	Action              string // the one action that clears the stop
	ResetsAt            time.Time
	NextCheck           time.Time
	At                  time.Time // when the stop was recorded
	Fault               bool      // an endpoint stop the endpoint's failure gave, which Decide retries
}

// PRFact is the task's pull request.
type PRFact struct {
	Number                    int
	URL, NodeID, Branch, Head string
	Heads                     []string        // every head CAVU published or took back
	Since                     time.Time       // the latest of the head's publish, CAVU's ready-marking and a person's action
	Export                    ExportedPayload // the export CAVU published last
	Seen                      *Observation    // the newest observation since the head was published; nil when none
	SeenAt                    time.Time       // when Seen was recorded
	Looked                    bool            // Seen was recorded after the event Since is the time of
	TakeBack                  bool            // a retry of a takeover or a conflict gives CAVU the head the next look shows
	MarkedReady               bool            // CAVU marked the pull request ready for review
	FixedHead                 string          // the head a run on failed checks was started from since the last human action
	Answered                  []string        // the ids of the requests follow-up runs were given; never cleared
}

// PrepareFailure is the newest failed prepare in the open run.
type PrepareFailure struct {
	Step, Output string
}

// SessionFact is the newest ended session.
type SessionFact struct {
	Outcome                string
	Changed                bool
	Title, Summary, Detail string
	HeadCommit             string // the commit the session froze, which an export takes
	Questions              []string
	SuggestedAnswers       []string // one per question, the answer the agent would assume
	WhereToLook            []string // the parts of the change the session says need a person's eyes first
	ResetsAt               time.Time
}

// Resume is a person's retry or answer that cleared a stop.
type Resume struct {
	From   string // the stop reason that was cleared
	Answer string
}

// Reduce folds a task's events, oldest first, into its facts in one pass.
func Reduce(events []store.Event) Facts {
	var (
		f     Facts
		meter turnMeter
		clock sessionClock
	)

	for _, e := range events {
		f.Turns += meter.charge(e)
		elapsed := clock.charge(e)
		f.ActiveTime += elapsed

		if !f.Cancelled {
			f.SessionTime += elapsed
		}

		f.apply(e)
	}

	return f
}

// A crash can leave only a binding or reservation. Count through that event
// and start a new interval on recovery, excluding the wait between attempts.
type sessionClock struct {
	through time.Time
}

func (c *sessionClock) charge(e store.Event) time.Duration {
	from := c.through

	switch e.Type {
	case SessionStarted, ReviewStarted:
		c.through = e.At

		return 0
	case ThreadBound, TurnReserved:
		if e.RunID == 0 || from.IsZero() || !e.At.After(from) {
			return 0
		}

		c.through = e.At
	case Stopped:
		c.through = time.Time{}

		// A configuration stop may be hours later. Older runner faults
		// only identify a cut when they carry the session's missing cost.
		p := decode[StoppedPayload](e.Payload)
		legacyFault := p.Reason == StopSandbox && p.CostMissing

		if !p.SessionCut && !legacyFault {
			return 0
		}
	case SessionEnded, ReviewEnded, SessionCut:
		c.through = time.Time{}
	case RunEnded, HumanRestored:
		c.through = time.Time{}

		return 0
	default:
		return 0
	}

	if from.IsZero() {
		return 0
	}

	return max(0, e.At.Sub(from))
}

// Codex spends turns at admission, even if the session has no end. An
// issue screen has no run and spends only its own allowance.
type turnMeter struct {
	reserved bool
}

func (m *turnMeter) charge(e store.Event) int {
	switch e.Type {
	case SessionStarted, ReviewStarted:
		m.reserved = false
	case TurnReserved:
		if e.RunID != 0 {
			m.reserved = true

			return 1
		}
	case SessionEnded, ReviewEnded:
		if !m.reserved {
			return decode[SessionCutPayload](e.Payload).Turns
		}
	}

	return 0
}

// TurnsAndDuration counts lifetime turns and the elapsed time of the latest start.
// Time spent back in draft does not extend the cancelled attempt.
func TurnsAndDuration(events []store.Event) (turns int, d time.Duration) {
	var (
		started time.Time
		meter   turnMeter
	)

	for _, e := range events {
		turns += meter.charge(e)

		switch e.Type {
		case TaskStarted:
			started = e.At
		case HumanRestored:
			started = time.Time{}
		}

		if !started.IsZero() {
			d = e.At.Sub(started)
		}
	}

	return turns, d
}

// apply ignores run-scoped results while no run is open, since those facts
// describe the open run.
func (f *Facts) apply(e store.Event) {
	switch e.Type {
	case SessionStarted, ReviewStarted, ScreenStarted:
		f.unpriced = false
	case TurnReserved:
		// The result and usage can be lost after the subscription was charged.
		if !f.unpriced {
			f.CostMissing++
			f.unpriced = true
		}
	}

	switch e.Type {
	case TaskStarted:
		f.Started = true
		f.humanAction(e)
	case HumanAnswered:
		text := decode[HumanAnsweredPayload](e.Payload).Text
		f.resume(text)
		f.humanAction(e)
		f.Answers = append(f.Answers, text)
	case HumanRetried:
		// A retry of a takeover gives the branch back to CAVU, and so does one of a
		// conflict, which a person resolves with a commit, maybe after the last look.
		if f.PR != nil && (f.stoppedFor(StopTakenOver) || f.stoppedFor(StopConflict)) {
			f.PR.TakeBack = true
		}

		if f.retryKeepsSession() {
			f.clearStop(e)
		} else {
			f.resume("")
			f.humanAction(e)

			if f.unconfirmed != nil {
				f.pending, f.unconfirmed = f.unconfirmed, nil
			}
		}
	case HumanCancelled:
		f.Cancelled, f.Cancel = true, decode[HumanCancelledPayload](e.Payload)
		f.humanAction(e)
	case HumanRestored:
		f.RestorePending, f.LastHumanEventID = true, e.ID
	case RunStarted:
		// The new run is what a resume from environment asked for.
		if f.resumedFrom(StopEnvironment) {
			f.Resumed = nil
		}

		// A fix run, started from the pull request's head, goes on with the
		// task's session; any other run starts afresh.
		p := decode[RunStartedPayload](e.Payload)
		if f.Selection == nil {
			f.Selection = p.Selection
		}

		if p.Head == "" {
			f.SessionID, f.Role, f.Review = "", "", ReviewFact{}
			f.worker, f.threads = "", nil
		}

		if f.LastRun == 0 {
			f.StartCommit = p.Start
		}

		f.resetRun()
		f.RunOpen, f.Exported, f.RunReason, f.RunRequests, f.RunHead = true, false, p.Reason, p.Requests, p.Head
		f.LastRun, f.Home, f.BatchRun = e.RunID, false, f.BatchRun || f.inBatch
		f.fixRunStarted(p)
	case RunEnded:
		// Only a publish of an export gives the task a pull request.
		f.Verified = f.Verified || f.PR != nil
		f.resetRun()
		f.RunEndedAt = e.At
		f.RunOpen, f.Home = false, decode[RunEndedPayload](e.Payload).KeptHome
	case HomeRemoved:
		// A result, recorded after the release: it closes no stop, or a cancelled
		// task would be stopped again.
		f.Home = false
	case BatchJoined, BatchLeft:
		f.inBatch = e.Type == BatchJoined
	case IssueImported, ScreenStarted, ScreenEnded, ScreenRetried, IssueApproved:
		f.imported(e)
	case TurnReserved:
		f.imported(e)

		if q := f.pending; q != nil && q.claim.ID == decode[TurnReservedPayload](e.Payload).ClaimID {
			q.admitted = true
		}
	case ThreadBound:
		p := decode[ThreadBoundPayload](e.Payload)
		if q := f.pending; q != nil && q.claim.ID == p.ClaimID && q.claim.SessionID == p.SessionID && p.Harness == HarnessCodex {
			if f.threads == nil {
				f.threads = make(map[string]string)
			}

			f.threads[p.SessionID], q.replaced = p.ThreadID, p.Missing != ""
		}
	case IssueDismissed:
		f.imported(e)
		f.Cancelled = true
		f.humanAction(e)
	case BatchFinished:
		// The batch is complete from here: the watch starts again, as at a person's action.
		f.clearStop(e)
	case PrepareStarted:
		f.claimed()

		if f.RunOpen {
			f.Prepared, f.PrepareFailure, f.Ecosystems = false, nil, nil
		}
	case Prepared:
		f.Resumed = nil
		if f.RunOpen {
			f.Prepared = true
			f.Ecosystems = decode[PreparedPayload](e.Payload).Ecosystems
		}
	case PrepareFailed:
		f.Resumed = nil
		if f.RunOpen {
			p := decode[PrepareFailedPayload](e.Payload)
			f.PrepareFailure = &PrepareFailure{Step: p.Step, Output: p.Output}
		}
	case SessionStarted:
		f.sessionStarted(decode[SessionStartedPayload](e.Payload))
	case SessionCut:
		f.recordCost(decode[SessionCutPayload](e.Payload).CostMissing)
	case SessionEnded:
		p := decode[SessionEndedPayload](e.Payload)
		if q := f.pending; q != nil && q.canRetry(p.Outcome) {
			w := q.request
			// A binding alone does not mean the opening task or fresh fix
			// reached the model. Keep the full input on an unsent retry.
			if q.admitted {
				w.Resume = f.threads[w.SessionID] != ""
			}

			w.RequireThread = w.RequireThread || p.Outcome == OutcomeTurnStopped
			f.retryWork = &w
		}

		if p.Outcome == OutcomeRecovery {
			f.unconfirmed = f.pending
		}

		f.sessionEnded(e.At, p.Outcome, p.CostMissing)

		f.Resumed = nil
		if f.RunOpen {
			f.Verify = ""
			f.Session = &SessionFact{
				Outcome: p.Outcome, Changed: p.Changed, Title: p.Title, Summary: p.Summary, Detail: p.Detail,
				HeadCommit: p.HeadCommit, Questions: p.Questions, SuggestedAnswers: p.SuggestedAnswers, WhereToLook: p.WhereToLook,
				ResetsAt: p.ResetsAt,
			}
			f.Assumptions = append(f.Assumptions, p.Assumptions...)
		}
	case VerifyStarted:
		f.claimed()

		if f.RunOpen {
			f.Verify = ""
		}
	case VerifyEnded:
		if f.RunOpen {
			p := decode[VerifyEndedPayload](e.Payload)
			f.Verify, f.LastVerifyOutput, f.VerifyCommand = p.Result, p.Output, p.Command
		}
	case ReviewStarted:
		f.claimed()

		p := decode[ReviewStartedPayload](e.Payload)
		f.startPrompt(p.Claim, WorkRequest{SessionID: p.SessionID, Role: RoleReview})
	case ReviewEnded:
		p := decode[ReviewEndedPayload](e.Payload)
		f.sessionEnded(e.At, p.Outcome, p.CostMissing)

		if f.RunOpen {
			f.reviewEnded(p)
		}
	case ExportStarted, PublishStarted, ReadyStarted, ReplyStarted, DescribeStarted:
		f.claimed()
	case Replied:
		f.Replied = true
	case Described:
		f.Described, f.DescribedEventID = decode[DescribedPayload](e.Payload), e.ID
	case Exported:
		f.Exported, f.Export = true, decode[ExportedPayload](e.Payload)
	case Published:
		f.published(decode[PublishedPayload](e.Payload), e.At)
	case PRObserved:
		f.observed(decode[PRObservedPayload](e.Payload), e.At)
	case PRReady:
		if f.PR != nil {
			f.PR.MarkedReady, f.PR.Since, f.PR.Looked = true, e.At, false
		}
	case Merged:
		f.Merged, f.OpenStop = true, nil
	case Stopped:
		p := decode[StoppedPayload](e.Payload)
		f.OpenStop = &StopFact{Reason: p.Reason, Explanation: p.Explanation, Action: p.Action, ResetsAt: p.ResetsAt, NextCheck: p.NextCheck, At: e.At, Fault: p.Fault}

		if p.Reason == StopSandbox || p.Fault {
			f.Faults++
		}

		if !p.NextCheck.IsZero() {
			f.UsageChecks++
		}

		f.recordCost(p.CostMissing)
	}

	if f.RestorePending && !f.RunOpen && !f.Home {
		// Cleanup belongs to the cancelled run. A fresh draft keeps only lifetime accounting.
		// The issue a task came from, and its screen, outlive the restore.
		*f = Facts{CostMissing: f.CostMissing, ActiveTime: f.ActiveTime, LastHumanEventID: f.LastHumanEventID, Import: f.Import}
	}
}

// A confirmed interruption needs a human retry. Otherwise keep an unsent
// prompt and keep readiness retries in the read-only phase.
func (q *pendingPrompt) canRetry(outcome string) bool {
	switch outcome {
	case OutcomeTurnStopped:
		return true
	case OutcomeUnfinished, OutcomeMaxTurns, OutcomeCrashed, OutcomeTimeout, OutcomeEndpointFailed, OutcomeUsageLimit, OutcomePaused, OutcomeRestricted, OutcomeUnsupported, OutcomeEndpoint:
		return !q.admitted || q.request.Mode == ModeReadiness
	}

	return false
}

// Hiding the session before a person's action keeps Decide from stopping again
// on the result the person just acted on.
func (f *Facts) humanAction(e store.Event) {
	f.clearStop(e)
	f.Session = nil
}

// clearStop closes the open stop and the review's halt, and restarts the
// count of the caps, of the budget and of the watch's clock from the human
// action e, after which the watch waits for a new look. The requests answered
// stay answered, and what was seen stays seen: a fix run whose failed prepare
// a person retries takes the requests that came since from it.
func (f *Facts) clearStop(e store.Event) {
	f.OpenStop, f.Review.Halt = nil, nil
	f.Continuations, f.VerifyFixes, f.ReviewFixes, f.Faults, f.CIFixes, f.CommentRuns = 0, 0, 0, 0, 0, 0
	f.UsageChecks = 0
	f.pauseAborts, f.retryAfterPause = 0, time.Time{}
	f.Turns, f.SessionTime, f.LastHumanEventID = 0, 0, e.ID

	if f.PR != nil {
		f.PR.FixedHead, f.PR.Since, f.PR.Looked = "", e.At, false
	}
}

func (f *Facts) sessionEnded(end time.Time, outcome string, costMissing bool) {
	f.pending = nil
	f.recordPause(end, outcome == OutcomePaused)

	if outcome == OutcomeReady || outcome == OutcomeDone || outcome == ReviewReviewed {
		f.UsageChecks = 0
	}

	f.recordCost(costMissing)
}

func (f *Facts) recordCost(missing bool) {
	if missing && !f.unpriced {
		f.CostMissing++
	}

	f.unpriced = false
}

// A peer's hold may clear between admission and the next decision. Let the
// first retry through immediately, but space repeated races without charging faults.
func (f *Facts) recordPause(at time.Time, paused bool) {
	if !paused {
		f.pauseAborts, f.retryAfterPause = 0, time.Time{}

		return
	}

	f.pauseAborts++
	if f.pauseAborts > 1 {
		f.retryAfterPause = at.Add(firstFaultWait)
	}
}

// claimed closes what an action's claim closes: the open stop, and the
// review's halt, which is no longer the newest thing that happened.
func (f *Facts) claimed() {
	f.OpenStop, f.Review.Halt = nil, nil
}

// resume records a retry or answer that clears an open stop; it must run
// before humanAction closes that stop.
func (f *Facts) resume(answer string) {
	if f.OpenStop != nil {
		f.Resumed = &Resume{From: f.OpenStop.Reason, Answer: answer}
	}
}

func (f *Facts) sessionStarted(p SessionStartedPayload) {
	f.claimed()
	restart := f.retryWork != nil && f.retryWork.SessionID == p.SessionID
	f.startPrompt(p.Claim, WorkRequest{SessionID: p.SessionID, Role: p.Role, Resume: p.Resume, Mode: p.Mode})

	if restart && f.pending != nil {
		f.pending.request = *f.retryWork
	}

	f.retryWork = nil

	if p.Automatic {
		switch {
		case restart || p.Mode == ModeContinue:
			f.Continuations++
		case p.Mode == ModeFixVerify:
			f.VerifyFixes++
		case p.Mode == ModeFixReview:
			f.ReviewFixes++
		}
	}

	if f.RunOpen {
		f.Session, f.Verify, f.Role = nil, "", p.Role
		if p.SessionID != "" {
			f.SessionID = p.SessionID
		}

		if p.Mode == ModeFixReview {
			f.Review.FixRan = true
		}
	}
}

func (f *Facts) startPrompt(c InferenceClaim, w WorkRequest) {
	if f.Selection == nil || f.Selection.Harness != HarnessCodex || f.Selection.Connection != c.Connection ||
		c.ID == "" || c.SessionID == "" || c.SessionID != w.SessionID || c.MessageID == "" {
		f.pending = nil

		return
	}

	if w.Role == RoleWork && f.worker == "" {
		f.worker = w.SessionID
	}

	if q := f.pending; q != nil && q.claim.MessageID == c.MessageID && q.claim.SessionID == c.SessionID {
		q.claim = c

		return
	}

	f.pending = &pendingPrompt{claim: c, request: f.withInput(w)}
}

func (f *Facts) pendingReview() bool {
	return f.pending != nil && f.pending.request.Role == RoleReview
}

func (f *Facts) retryKeepsSession() bool {
	if f.Review.Halt != nil || f.pendingReview() {
		return true
	}

	// A cap can prevent the next action after readiness, verification or
	// review. Retry must still take that action with its original inputs.
	if f.stoppedFor(StopBudget) || f.stoppedFor(StopTimeout) {
		return f.Session == nil || f.Session.Outcome == OutcomeDone || f.Session.Outcome == OutcomeReady
	}

	return f.OpenStop != nil && keepsSession[f.OpenStop.Reason]
}

// keepsSession are the stops whose retry is no resume.
var keepsSession = map[string]bool{
	StopSandbox: true, StopPushRejected: true, StopCIFailed: true, StopCITimeout: true, StopNoChecks: true, StopConflict: true,
	StopTakenOver: true, StopChangesRequested: true, StopImages: true,
}

// published records the head a publish put on the task's branch, the export
// it took there, and its pull request, whose new head nothing has been seen of yet.
func (f *Facts) published(p PublishedPayload, at time.Time) {
	pr := f.PR
	if pr == nil {
		pr = &PRFact{}
	}

	pr.Number, pr.URL, pr.NodeID, pr.Branch, pr.Head = p.Number, p.URL, p.NodeID, p.Branch, p.Head
	pr.Heads, pr.Since, pr.Export, pr.Seen = append(pr.Heads, p.Head), at, f.Export, nil
	pr.Looked, pr.TakeBack = false, false
	f.PR, f.Section = pr, p.Section
}

// observed records what the forge showed of the pull request, and gives CAVU
// the head it shows when a retry owes that and the head is not one of CAVU's.
// A merge closes the open stop: a done task has nothing left to retry. A task
// of a batch is made done by the batch's settle only, which knows whether the
// merge held its change.
func (f *Facts) observed(o Observation, at time.Time) {
	switch o.State {
	case PRMerged:
		f.MergedHead = o.Head
		if !f.inBatch {
			f.Merged, f.OpenStop = true, nil
		}
	case PRClosed:
		f.Cancelled = true
	}

	if pr := f.PR; pr != nil {
		if pr.TakeBack && !slices.Contains(pr.Heads, o.Head) {
			pr.Head, pr.Heads = o.Head, append(pr.Heads, o.Head)
		}

		pr.Seen, pr.SeenAt, pr.Looked, pr.TakeBack = &o, at, true, false
	}
}

// fixRunStarted counts a run on the pull request's failed checks, which
// handles its head, and one on its reviewers' requests, which answers them.
func (f *Facts) fixRunStarted(p RunStartedPayload) {
	if f.PR == nil {
		return
	}

	switch p.Reason {
	case ReasonCIFix:
		f.CIFixes++
		f.PR.FixedHead = p.Head
	case ReasonComments:
		f.CommentRuns++
		f.PR.Answered = append(f.PR.Answered, p.Requests...)
	}
}

// resetRun forgets the run but the task's session, its role and the review,
// which outlive it: the export that ends a run reads the review, and a fix run
// goes on with all three. A run that is no fix run forgets them as it starts.
// The run's reason and requests outlive it too, for the run that replaces it.
func (f *Facts) resetRun() {
	f.pending, f.retryWork, f.unconfirmed = nil, nil, nil
	if f.worker != "" {
		f.SessionID, f.Role = f.worker, RoleWork
	}

	f.Prepared, f.PrepareFailure, f.Ecosystems = false, nil, nil
	f.Session, f.Verify, f.LastVerifyOutput, f.VerifyCommand = nil, "", "", ""
	f.Assumptions, f.RunHead, f.Replied = nil, "", false
}

// decode reads a payload. One that does not decode reads as empty, so the event
// still counts by its type: a garbled stop or session end still stops the task.
func decode[T any](raw json.RawMessage) T {
	var p T
	if err := json.Unmarshal(raw, &p); err != nil {
		var empty T

		return empty
	}

	return p
}
