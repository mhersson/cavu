// Package engine holds the task lifecycle: a task's state is what its
// append-only events add up to, and each next action is decided from that
// state alone. A batch's state follows from its tasks' in the same way. It
// also gives what a person reads about a task and a batch.
package engine

import "time"

// Event types, each with the actor that records it. A type with a payload
// encodes it as the struct named after the type with a Payload suffix.
const (
	TaskStarted     = "task_started"     // user, or engine in a batch's turn
	HumanAnswered   = "human_answered"   // user
	HumanRetried    = "human_retried"    // user
	HumanCancelled  = "human_cancelled"  // user, or engine at a batch's merge or close
	HumanRestored   = "human_restored"   // user
	RunStarted      = "run_started"      // engine
	PrepareStarted  = "prepare_started"  // engine
	Prepared        = "prepared"         // runner
	PrepareFailed   = "prepare_failed"   // runner
	ThreadBound     = "thread_bound"     // engine
	TurnReserved    = "turn_reserved"    // engine
	SessionStarted  = "session_started"  // engine
	AgentStarted    = "agent_started"    // runner
	AgentText       = "agent_text"       // agent
	AgentTool       = "agent_tool"       // agent
	RateLimit       = "rate_limit"       // agent
	EgressDenied    = "egress_denied"    // runner
	SessionEnded    = "session_ended"    // runner
	SessionCut      = "session_cut"      // runner
	VerifyStarted   = "verify_started"   // engine
	VerifyEnded     = "verify_ended"     // runner
	ReviewStarted   = "review_started"   // engine
	ReviewEnded     = "review_ended"     // runner
	ExportStarted   = "export_started"   // engine
	Exported        = "exported"         // runner
	PublishStarted  = "publish_started"  // engine
	Published       = "published"        // runner
	PRObserved      = "pr_observed"      // runner
	ReadyStarted    = "ready_started"    // engine
	PRReady         = "pr_ready"         // runner
	ReplyStarted    = "reply_started"    // engine
	Replied         = "replied"          // runner
	DescribeStarted = "describe_started" // engine
	Described       = "described"        // runner
	Merged          = "merged"           // user, or engine at a batch's merge
	Stopped         = "stopped"          // engine
	RunEnded        = "run_ended"        // engine
	HomeRemoved     = "home_removed"     // engine
	BatchJoined     = "batch_joined"     // user
	BatchLeft       = "batch_left"       // user or engine
	BatchFinished   = "batch_finished"   // user, on the newest verified task of a batch finished there
	IssueImported   = "issue_imported"   // engine, the first event of a task imported from an issue
	ScreenStarted   = "screen_started"   // engine
	ScreenEnded     = "screen_ended"     // runner, or engine for a screen it found cut off
	ScreenRetried   = "screen_retried"   // user
	IssueApproved   = "issue_approved"   // user
	IssueDismissed  = "issue_dismissed"  // user
)

// ProgressTypes are the event types a session reports while it runs; Reduce reads none of them.
var ProgressTypes = []string{AgentStarted, AgentText, AgentTool, RateLimit, EgressDenied}

// Session outcomes.
const (
	OutcomeDone           = "done"
	OutcomeBlocked        = "blocked"
	OutcomeFailed         = "failed"
	OutcomeUnfinished     = "unfinished"
	OutcomeCrashed        = "crashed"
	OutcomeRecovery       = "recovery_failed"
	OutcomeTurnStopped    = "turn_stopped"
	OutcomeMaxTurns       = "max_turns"
	OutcomeTimeout        = "timeout"
	OutcomeUsageLimit     = "usage_limit"
	OutcomePaused         = "paused"          // another task paused the connection before admission
	OutcomeEndpoint       = "endpoint"        // the model endpoint refused the session's requests
	OutcomeEndpointFailed = "endpoint_failed" // temporary failure or throttling
	OutcomeRestricted     = "restricted"      // the connection needs the owner's attention
	OutcomeUnsupported    = "unsupported"     // the selected model or request cannot be used
	OutcomeReady          = "ready"           // a readiness turn found nothing missing
	OutcomeBudget         = "budget"          // the proxy's count reached the budget the session was given
	OutcomeUnmetered      = "unmetered"       // the proxy could not price or meter a model call; the detail says why
)

// Verify results.
const (
	ResultPassed  = "passed"
	ResultFailed  = "failed"
	ResultTimeout = "timeout"
	ResultWaived  = "waived"
)

// Work modes, of a session and of the work action that starts it.
const (
	ModeReadiness = "readiness"
	ModeStart     = "start"
	ModeContinue  = "continue"
	ModeFixVerify = "fix_verify"
	ModeAnswer    = "answer"
	ModeFixReview = "fix_review"
	ModeFixCI     = "fix_ci"   // a resumed session on the checks that failed on the task's pull request
	ModeComments  = "comments" // a resumed session on reviewers' requests on the task's pull request
)

// Run reasons of the runs that answer a pull request's failed checks and its
// reviewers' requests.
const (
	ReasonCIFix    = "ci_fix"
	ReasonComments = "comments"
)

// Roles of a session, each with its model and effort.
const (
	RoleWork   = "work"
	RoleReview = "review"
	RoleStrong = "strong" // a fresh session that takes over the review's last fix rounds
)

// Review outcomes besides the session outcomes that stop a task.
const (
	ReviewReviewed = "reviewed"
	ReviewFailed   = "failed" // the reviewer gave no verdict
)

// Event payloads. A zero time is left out of the JSON. Why is the one line
// Decide gave for the action a claim records.
type (
	TaskStartedPayload struct {
		Batch string `json:"batch,omitempty"` // the batch whose turn started the task; "" for a person's start
	}

	HumanAnsweredPayload struct {
		Text string `json:"text"`
	}

	// HumanCancelledPayload names, for a cancel of a task of a batch by the
	// batch's merge or close or a person's action on the batch, the batch and
	// why; a person's cancel of the task alone has neither.
	HumanCancelledPayload struct {
		Batch string `json:"batch,omitempty"`
		Why   string `json:"why,omitempty"`
	}

	// MergedPayload names, for the engine's merge of a task of a batch, the
	// batch whose pull request held its change; a person's merge has none.
	MergedPayload struct {
		Batch string `json:"batch,omitempty"`
	}

	RunStartedPayload struct {
		Image     string     `json:"image,omitempty"` // A replay can be driven by a server with a different image.
		Selection *Selection `json:"selection,omitempty"`
		Reason    string     `json:"reason"`
		Head      string     `json:"head,omitempty"`     // the pull request's head a fix run starts from
		Requests  []string   `json:"requests,omitempty"` // a comments run's: the ids of the reviewers' requests it is given
		Start     string     `json:"start,omitempty"`    // a task of a batch's: the commit after the setup, its batch's last verified one at its first run
	}

	PrepareStartedPayload struct {
		Why string `json:"why"`
	}

	PreparedPayload struct {
		BaseCommit    string   `json:"base_commit"`
		Tools         []string `json:"tools"`
		IgnoredTools  []string `json:"ignored_tools,omitempty"` // repository entries detection declined to install
		Ecosystems    []string `json:"ecosystems,omitempty"`
		NodeManifests []string `json:"node_manifests,omitempty"` // the package.json files that selected node
		Baseline      string   `json:"baseline"`                 // result of the verify on the base commit
	}

	PrepareFailedPayload struct {
		Step   string `json:"step"`
		Output string `json:"output"`
	}

	ThreadBoundPayload struct {
		ClaimID   string `json:"claim_id"`
		Harness   string `json:"harness"`
		SessionID string `json:"session_id"`
		ThreadID  string `json:"thread_id"`
		Missing   string `json:"missing,omitempty"` // the confirmed missing thread this one replaces
	}

	TurnReservedPayload struct {
		ClaimID  string `json:"claim_id"`
		Sequence int    `json:"sequence"`
	}

	SessionStartedPayload struct {
		Claim InferenceClaim `json:"claim,omitzero"`

		Mode      string `json:"mode"`
		SessionID string `json:"session_id"`
		Resume    bool   `json:"resume"`
		Automatic bool   `json:"automatic"` // counted toward its mode's cap
		Role      string `json:"role,omitempty"`
		Why       string `json:"why,omitempty"`
	}

	AgentStartedPayload struct {
		Version string `json:"version"`
	}

	AgentTextPayload struct {
		Text string `json:"text"`
	}

	AgentToolPayload struct {
		Name    string `json:"name"`
		Summary string `json:"summary"`
	}

	RateLimitPayload struct {
		Window   string    `json:"window"`
		Status   string    `json:"status"`
		ResetsAt time.Time `json:"resets_at,omitzero"`
	}

	EgressDeniedPayload struct {
		Host  string `json:"host"`
		Count int    `json:"count,omitempty"` // on the row a session's end adds for Host: its denials after the first
	}

	// SessionCutPayload is the payload of the event that carries the usage of a
	// session or review its caller cut. End events share its turn field.
	SessionCutPayload struct {
		Turns       int  `json:"turns"`
		CostMissing bool `json:"cost_missing,omitempty"`
	}

	SessionEndedPayload struct {
		Outcome          string    `json:"outcome"`
		Title            string    `json:"title"`
		Summary          string    `json:"summary"`
		Assumptions      []string  `json:"assumptions"`
		Questions        []string  `json:"questions"`
		SuggestedAnswers []string  `json:"suggested_answers,omitempty"` // one per question, "" where the agent gave none
		WhereToLook      []string  `json:"where_to_look,omitempty"`
		Changed          bool      `json:"changed"`
		HeadCommit       string    `json:"head_commit,omitempty"`
		Turns            int       `json:"turns"`
		CostEstimateUSD  float64   `json:"cost_estimate_usd"`
		CostMissing      bool      `json:"cost_missing,omitempty"` // the estimate does not cover the session
		ResetsAt         time.Time `json:"resets_at,omitzero"`
		Detail           string    `json:"detail"`
	}

	VerifyStartedPayload struct {
		Why string `json:"why"`
	}

	VerifyEndedPayload struct {
		Result     string `json:"result"`
		Command    string `json:"command"`
		ExitCode   int    `json:"exit_code"`
		Output     string `json:"output"`
		DurationMS int64  `json:"duration_ms"`
	}

	ReviewStartedPayload struct {
		Claim InferenceClaim `json:"claim,omitzero"`

		SessionID string `json:"session_id"`
		Scoped    bool   `json:"scoped"`
		Head      string `json:"head"`
		Why       string `json:"why"`
	}

	ReviewEndedPayload struct {
		Outcome         string    `json:"outcome"` // reviewed, failed, or a session outcome that stops
		Head            string    `json:"head"`
		Scoped          bool      `json:"scoped"`
		Asked           Verdict   `json:"asked"`               // does it do what the task asked
		Built           Verdict   `json:"built"`               // is it well built
		Findings        []Finding `json:"findings"`            // a full review's findings; a scoped one's breakage in the fix
		Addressed       []bool    `json:"addressed,omitempty"` // scoped: one per finding that was open, in their order
		Turns           int       `json:"turns"`
		CostEstimateUSD float64   `json:"cost_estimate_usd"`
		CostMissing     bool      `json:"cost_missing,omitempty"` // the estimate does not cover the review
		ResetsAt        time.Time `json:"resets_at,omitzero"`
		Detail          string    `json:"detail"`
	}

	ExportStartedPayload struct {
		Why string `json:"why"`
	}

	ExportedPayload struct {
		HeadCommit   string   `json:"head_commit"`
		DiffPath     string   `json:"diff_path"`
		BundlePath   string   `json:"bundle_path"`
		FilesChanged int      `json:"files_changed"`
		DiffStat     []string `json:"diff_stat"`
		Flagged      Flagged  `json:"flagged"`
	}

	PublishStartedPayload struct {
		Why string `json:"why"`
	}

	// PublishedPayload is the branch the push took, the head on it, and the
	// task's pull request.
	PublishedPayload struct {
		Branch string `json:"branch"`
		Head   string `json:"head"`
		Number int    `json:"number"`
		URL    string `json:"url"`
		NodeID string `json:"node_id"`
		// Section is a task of a batch's own part of the batch's text, rendered
		// at the publish from facts its run's end clears.
		Section string `json:"section,omitempty"`
	}

	PRObservedPayload = Observation

	ReadyStartedPayload struct {
		Why string `json:"why"`
	}

	ReplyStartedPayload struct {
		Why string `json:"why"`
	}

	DescribeStartedPayload struct {
		Why string `json:"why"`
	}

	// DescribedPayload is what a text CAVU wrote on a batch's pull request
	// covers: the batch's first Tasks tasks, and whether it said the batch is complete.
	DescribedPayload struct {
		Tasks    int  `json:"tasks"`
		Complete bool `json:"complete,omitempty"`
	}

	StoppedPayload struct {
		Reason      string    `json:"reason"`
		Explanation string    `json:"explanation"`
		Action      string    `json:"action"` // the one action that clears the stop
		ResetsAt    time.Time `json:"resets_at,omitzero"`
		NextCheck   time.Time `json:"next_check,omitzero"`
		CostMissing bool      `json:"cost_missing,omitempty"`
		SessionCut  bool      `json:"session_cut,omitempty"`
		Fault       bool      `json:"fault,omitempty"`  // an endpoint stop the endpoint's failure gave, which Decide retries; false when it refused
		Why         string    `json:"why,omitempty"`    // empty for a runner fault, a run config that cannot be built, an export problem or a rejected push
		Detail      string    `json:"detail,omitempty"` // the whole text of a runner fault, a run config that cannot be built, an export problem or a rejected push
	}

	RunEndedPayload struct {
		Outcome  string `json:"outcome"` // "exported", "finished", or the stop reason that ended the run
		Why      string `json:"why,omitempty"`
		KeptHome bool   `json:"kept_home"` // the run's release keeps the task's home, for a later run to resume its session
	}

	HomeRemovedPayload struct {
		Why string `json:"why"`
	}

	// BatchJoinedPayload names the batch the task joined, as it was named then.
	BatchJoinedPayload struct {
		Name string `json:"name"`
	}

	BatchLeftPayload     = BatchJoinedPayload
	BatchFinishedPayload = BatchJoinedPayload
)

// Screen outcomes: a screen that ends with neither verdict is incomplete, and
// its issue stays held.
const (
	ScreenPass       = "pass"
	ScreenFlag       = "flag"
	ScreenIncomplete = "incomplete"
)

// The payloads of an imported issue's events.
type (
	// IssueImportedPayload is the issue the task was imported from.
	IssueImportedPayload struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	}

	ScreenStartedPayload struct {
		Claim InferenceClaim `json:"claim,omitzero"`

		Selection *Selection `json:"selection,omitempty"`
		Images    bool       `json:"images"` // the issue's images are fetched and screened
		Why       string     `json:"why"`
	}

	// ScreenEndedPayload is how a screen ended: Trigger is a flag's, what in
	// the issue set it off, and Detail an incomplete screen's, why it gave no
	// verdict. Images is how many of the issue's images it screened and the
	// task got.
	ScreenEndedPayload struct {
		Version         string    `json:"version,omitempty"`
		Outcome         string    `json:"outcome"`
		Trigger         string    `json:"trigger,omitempty"`
		Detail          string    `json:"detail,omitempty"`
		Failure         string    `json:"failure,omitempty"`
		ResetsAt        time.Time `json:"resets_at,omitzero"`
		Images          int       `json:"images"`
		LeftOut         int       `json:"left_out,omitempty"` // the issue's images left out for their size or type
		Spent           bool      `json:"spent,omitempty"`    // an incomplete screen's: the task's money cap was spent, so none ran
		Turns           int       `json:"turns"`
		CostEstimateUSD float64   `json:"cost_estimate_usd"`
		CostMissing     bool      `json:"cost_missing,omitempty"`
	}
)
