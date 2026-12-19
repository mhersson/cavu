package engine

import (
	"context"
	"time"

	"github.com/mhersson/cavu/internal/store"
)

// RunConfig is everything a runner needs for one run. Serialisable: a
// networked runner will receive it over the wire.
type RunConfig struct {
	Claim                    InferenceClaim
	ThreadID, MessageID      string // bound thread and logical prompt, independent of an attempt's claim
	Recover, RecoverAdmitted bool   // interrupted prompt, and whether any attempt was admitted
	RecoverReplacement       bool   // the interrupted prompt already replaced its missing thread
	PriorAnswers             []string
	WithoutModel             bool   // only work and review use the run's model route or credentials
	Harness, Connection      string // selected harness and opaque account reference, never a credential
	TaskID, RunID, ProjectID int64
	InstanceID, Image        string
	// Repo is the project's repository and the task's branch. Head is the
	// pull request's head a run on a task with one starts from, "" for any
	// other run. Start is the commit the workspace is moved to after the
	// setup, "" for a run from the base commit. Without a Head, a run at
	// Start is a first run that skips the baseline; with one, Head decides
	// where the run starts, and the task's change is measured from Start.
	Repo struct {
		URL, BaseBranch, BaseCommit, Branch, Head, Start string
		Access                                           ForgeAccess
		IgnoredChecks, ReviewBots                        []string // the project's forge policy
	}
	Setup struct {
		Command       string
		Env, Secrets  map[string]string
		ToolOverrides map[string]string
		EgressHosts   []string
	}
	Verify struct {
		Commit         string // expected frozen HEAD, empty for the baseline
		Command        string
		Waived         bool
		Timeout        time.Duration
		BaselineCommit string
		BaselinePassed bool
	}
	Endpoint struct{ Mode, URL, AuthHeader, Credential string }
	Agent    struct {
		Model, Effort  string
		Review, Strong struct{ Model, Effort string } // each falls back on the work model and effort
		MaxTurns       int
		Timeout        time.Duration
		WebTools       bool
		// Instance is what the instance gives every session: its instruction
		// file's text, and its skills directory's files by their path under it.
		Instance struct {
			Instructions string
			Skills       map[string]File
		}
	}
	Identity struct{ Name, Email string }
	Task     struct {
		Title, Body string
		Images      []TaskImage // in the order added, in a work or review action's config alone
	}
	// Budget is what the run's model calls may still spend, set in key mode
	// while a money cap is in force; the proxy counts it against Prices.
	Budget struct {
		Capped   bool
		MicroUSD int64
		Prices   map[string]Price
	}
	// Ecosystems are what the run's prepare detected, for Work, Verify and
	// Export; never a setting, and empty for Prepare.
	Ecosystems []string
	// Batch is the task's place in its batch, nil for a plain task.
	Batch *BatchContext
}

// BatchContext is a task's place in its batch: the batch's name, the task's
// position counted from 1 of Size, and the titles of the tasks before it, in
// order. Its fields are prompts.BatchData's, in the same order, so the runner
// converts it.
type BatchContext struct {
	Name           string
	Position, Size int
	Before         []string
}

// ForgeAccess is the credential for the forge a project's repository is on:
// a personal access token, or a GitHub App's id and private key (PEM). Its
// fields are forge.Access's, in the same order, so the runner converts it.
type ForgeAccess struct {
	Token  string
	AppID  int64
	AppKey string
}

// Comment is a reviewer's request on the task's pull request. ID is a
// review's id, or the id of a thread's newest comment by an allowed author.
// Its fields are forge.Comment's, in the same order, so the runner converts it.
type Comment struct {
	ID     string `json:"id"`
	Author string `json:"author"`
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Body   string `json:"body"`
}

// File is one file of the instance's skills directory.
type File struct {
	Data       []byte
	Executable bool
}

// TaskImage is an image of the task, by the name it was given, with its
// stored type.
type TaskImage struct {
	Name, Type string
	Data       []byte
}

// RunRef names a run's containers and volumes. It holds no secret and no
// setting but the instance id, so a release never waits on one that can no
// longer be read. Image is the loop's own, never a setting: a runner needs it
// even to remove a run's containers.
type RunRef struct {
	InstanceID, Image        string
	TaskID, RunID, ProjectID int64
}

// Remove is what a release removes besides the run's containers.
type Remove int

const (
	KeepVolumes Remove = iota // stop the containers
	RemoveRun                 // and remove the run's volumes
	RemoveAll                 // and the task's home
)

// Runner carries out a run's actions where a container runtime exists.
type Runner interface {
	// Prepare starts from empty run volumes: clone, toolchains, setup, baseline
	// verify. Work, Review, Verify and Export bring the run's containers up
	// themselves when they are not running, so a restart needs no second prepare.
	// A prepare at a head keeps the task's home, runs no baseline and ends with
	// the workspace at the head.
	Prepare(ctx context.Context, c RunConfig) (PrepareResult, error)
	// Work returns how the session ended as a result, endpoint failures and
	// usage limits included; an error means the sandbox itself failed, and
	// comes with the session's Usage and Turns so far. A missing session can
	// be started under its id. Progress is never called after Work returns.
	Work(ctx context.Context, c RunConfig, w WorkRequest, progress func(Progress)) (WorkResult, error)
	Verify(ctx context.Context, c RunConfig) (VerifyResult, error)
	// Review runs one read-only review session on the frozen head and changes
	// nothing in the workspace. An error comes with the session's Usage and
	// Turns so far.
	Review(ctx context.Context, c RunConfig, r ReviewRequest, progress func(Progress)) (ReviewResult, error)
	// Export exports commit, the work a session froze, never the working tree.
	// It is safe to repeat for the same run.
	Export(ctx context.Context, c RunConfig, commit string) (ExportResult, error)
	// Publish imports an exported change's bundle into the project's mirror,
	// pushes its head to the task's branch and, for a first publish, opens a
	// draft pull request. A rejection is a result. Each part is safe to repeat,
	// so a retry finishes a publish that failed half way.
	Publish(ctx context.Context, c RunConfig, p PublishRequest) (PublishResult, error)
	// Release is safe to repeat, and succeeds when nothing exists to release.
	Release(ctx context.Context, ref RunRef, remove Remove) error
	// RemoveProject removes the project's cache and mirror volumes under ref's
	// instance, image and project id, with run and task id 0; a volume that
	// does not exist is no error, one a container holds is.
	RemoveProject(ctx context.Context, ref RunRef) error
	// Observe reads pull request number from the forge. Observe, Ready,
	// Reply and Describe start no container, and return a *RateLimited while
	// the forge limits their requests.
	Observe(ctx context.Context, c RunConfig, number int) (Observation, error)
	// Ready marks the pull request with node id nodeID ready for review; one
	// that is ready already is no change.
	Ready(ctx context.Context, c RunConfig, nodeID string) error
	// Reply posts body as one comment on pull request number, never in a
	// review thread, with the run's secrets masked.
	Reply(ctx context.Context, c RunConfig, number int, body string) error
	// Describe replaces the text of pull request number with body, with the
	// run's secrets masked, and keeps its title. It is safe to repeat.
	Describe(ctx context.Context, c RunConfig, number int, body string) error
	// CheckEnvironment prepares a project as a run does, under run and task id
	// 0 and never reusing a baseline, then releases it with its volumes. It
	// also returns the verify command the repository suggests, or "".
	CheckEnvironment(ctx context.Context, c RunConfig) (res PrepareResult, verifySuggestion string, err error)
	// NewIssues reads q's repository's issues, open or closed, and pull
	// requests updated since q.Since, in the order they were created, from page
	// q.Page, at most a bound of them, and gives the issues created after
	// q.Since, with the page the next look starts at. It starts no
	// container, and returns a *RateLimited while the forge limits it.
	NewIssues(ctx context.Context, q IssueQuery) (IssueList, error)
	// Screen judges one imported issue in a sandbox of its own, under run, task
	// and project id 0, which it removes before it returns: a session that has
	// no tool reads the issue, and with c.Images its images, which a container
	// fetches first. A screen with neither verdict is a result, not an error.
	Screen(ctx context.Context, c ScreenConfig) (ScreenResult, error)
}

// PrepareResult is what preparing a run found. A failed step is a result, not an error.
type PrepareResult struct {
	BaseCommit    string
	Tools         []string
	IgnoredTools  []string // repository tool entries detection declined to install, as written
	Ecosystems    []string // detected at the base commit; later actions of the run get them back
	NodeManifests []string // the package.json files that selected node, by path from the root
	Baseline      string   // passed, reused, waived, failed, or skipped by a prepare at a head or a start commit; a failed baseline sets FailedStep to "baseline"
	FailedStep    string   // "", clone, toolchain, setup, baseline
	Output        string
}

// WorkRequest starts or resumes an agent session.
type WorkRequest struct {
	Mode, SessionID string
	Resume          bool
	RequireThread   bool      // a human retry of an interrupted turn must stay on its original thread
	Role            string    // work or strong, which picks the model and effort
	Detail          string    // the verify output for fix_verify, the answer for answer
	Findings        []Finding // fix_review: the open findings
	Comments        []Comment // comments: the reviewers' open requests
}

// ReviewRequest starts a separate session for each review.
type ReviewRequest struct {
	SessionID            string
	Head                 string    // the frozen commit under review
	FixBase              string    // scoped: the commit the previous review saw
	Findings             []Finding // scoped: the open findings to rule on
	Answers, Assumptions []string
	Summary              string // the working session's own summary: claims, not facts
}

// Progress is something a session reported before it ended.
type Progress struct {
	Type    string // an event type; the loop records agent_started, agent_text, agent_tool, rate_limit and egress_denied
	Payload any
}

// WorkResult is how a session ended.
type WorkResult struct {
	Outcome                string
	Title, Summary         string
	Detail                 string // the upstream status or error text for endpoint, usage_limit and crashed
	Assumptions, Questions []string
	SuggestedAnswers       []string // one per question, the answer the agent would assume
	WhereToLook            []string // the parts of the change the session says need a person's eyes first
	Changed                bool
	HeadCommit             string // the commit the session's work was frozen into
	Turns                  int
	CostEstimateUSD        float64
	CostMissing            bool // the session ended without a cost estimate
	ResetsAt               time.Time
	Usage                  []store.Usage
}

// ReviewResult is how a review ended: reviewed, failed, or a session outcome that stops.
type ReviewResult struct {
	Outcome         string
	Asked, Built    Verdict
	Findings        []Finding
	Addressed       []bool
	Detail          string
	Turns           int
	CostEstimateUSD float64
	CostMissing     bool // the session ended without a cost estimate
	ResetsAt        time.Time
	Usage           []store.Usage
}

// VerifyResult is the outcome of the verify command.
type VerifyResult struct {
	Result, Command, Output string
	ExitCode                int
	Duration                time.Duration
}

// ExportResult is the exported change. The artifacts come back as data,
// because a runner on another machine cannot write the server's files.
type ExportResult struct {
	HeadCommit   string
	Diff, Bundle []byte
	FilesChanged int
	DiffStat     []string      // git's summary of the diff: a line per file, a long list cut short, then the totals
	Files        []ChangedFile // every path the change adds, modifies or deletes, a rename as a delete and an add
	Problem      string        // non-empty: stop as agent_error with this text
}

// PublishRequest is an exported change to publish.
type PublishRequest struct {
	Bundle             []byte
	Head, Prev, Branch string // Prev: the head published before, "" for a first publish
	Number             int    // the task's pull request, 0 before the first publish
	Title, Body        string
}

// PublishResult is what a publish did: the branch the push took, the head on
// it, and the pull request.
type PublishResult struct {
	Branch, Head string
	Number       int
	URL, NodeID  string
	Rejected     string // non-empty: stop as push_rejected with this text
}

// ChangedFile is a path a change touches.
type ChangedFile struct {
	Path  string
	Added bool
	Size  int64 // of the file as the change leaves it, 0 for a deleted one
}

// IssueQuery asks for the new issues of a project's repository: those
// created after Since, among its issues and pull requests updated since then,
// in the order they were created, from Page.
type IssueQuery struct {
	RepoURL string
	Access  ForgeAccess
	Since   time.Time
	Page    int
}

// IssueList is one look's part of a repository's new issues, and the page
// the next look starts at. Its fields are forge.IssueList's, in the same
// order, but its issues the engine's.
type IssueList struct {
	Issues []Issue
	Next   int
}

// Issue is an open issue of a project's repository. Its fields are
// forge.Issue's, in the same order, so the runner converts it.
type Issue struct {
	Repo      string // the repository's identity: its host and the forge's id for it
	ID        int64  // the forge's id for the issue
	Number    int
	URL       string
	Title     string
	Body      string
	CreatedAt time.Time
}

// ScreenConfig is everything a runner needs to screen one imported issue, and
// nothing a session could use beyond its verdict: no project's command,
// variable or secret. Serialisable.
type ScreenConfig struct {
	Claim               InferenceClaim
	Harness, Connection string
	InstanceID, Image   string
	// Repo is where the issue's images come from, read only with Images.
	Repo struct {
		URL    string
		Access ForgeAccess
	}
	Issue struct {
		Number      int
		Title, Body string // the task's, which the agent would read
		// The issue as its import recorded it, which images come from alone:
		// the repository's identity and the forge's id for the issue.
		Repo string
		ID   int64
	}
	Images   bool
	Endpoint struct{ Mode, URL, AuthHeader, Credential string }
	Agent    struct {
		Model, Effort string
		Timeout       time.Duration
	}
	Budget struct {
		Capped   bool
		MicroUSD int64
		Prices   map[string]Price
	}
}

// ScreenResult is how a screen ended: a verdict, ScreenPass or ScreenFlag with
// the flag's Trigger, or ScreenIncomplete with why in Detail. Images are the
// images it screened, in the issue's order, which the task gets.
type ScreenResult struct {
	Version                  string // the executable that started the screen
	Outcome, Trigger, Detail string
	Failure                  string // the session outcome that prevented a verdict
	ResetsAt                 time.Time
	Images                   []TaskImage
	LeftOut                  int // the issue's images left out, as larger than a task's image may be or no image a task may have
	Turns                    int
	CostEstimateUSD          float64
	Usage                    []store.Usage
}
