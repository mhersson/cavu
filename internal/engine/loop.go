package engine

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mhersson/cavu/internal/auth"
	"github.com/mhersson/cavu/internal/redact"
	"github.com/mhersson/cavu/internal/store"
)

// Store is the part of *store.Store the engine uses; tests wrap it to inject a conflict.
type Store interface {
	CreateTask(ctx context.Context, t store.Task) (store.Task, error)
	Task(ctx context.Context, id int64) (store.Task, error)
	UpdateTask(ctx context.Context, t store.Task) error
	Project(ctx context.Context, id int64) (store.Project, error)
	CreateProject(ctx context.Context, p store.Project) (store.Project, error)
	UpdateProject(ctx context.Context, p store.Project) error
	Settings(ctx context.Context) (map[string]string, error)
	Events(ctx context.Context, taskID, afterID int64, limit int) ([]store.Event, error)
	EventsOmitting(ctx context.Context, taskID int64, omit ...string) ([]store.Event, error)
	LastEventID(ctx context.Context, taskID int64) (int64, error)
	Append(ctx context.Context, taskID, expectLast int64, events []store.Event, usage []store.Usage) (int64, error)
	UsageSince(ctx context.Context, taskID, afterEventID int64) ([]store.Usage, error)
	UsageBetween(ctx context.Context, from, to time.Time) ([]store.Usage, error)
	UsageTotals(ctx context.Context, taskID int64) ([]store.Usage, error)
	CreateRun(ctx context.Context, r store.Run) (store.Run, error)
	UpdateRun(ctx context.Context, r store.Run) error
	OpenRun(ctx context.Context, taskID int64) (store.Run, bool, error)
	SetTaskDeps(ctx context.Context, taskID int64, dependsOn []int64) error
	TaskDeps(ctx context.Context, taskID int64) ([]int64, error)
	LastEventIDs(ctx context.Context) (map[int64]int64, error)
	Projects(ctx context.Context) ([]store.Project, error)
	ProjectNames(ctx context.Context) (map[int64]string, error)
	Tasks(ctx context.Context, includeReplays bool) ([]store.Task, error)
	RemoveProject(ctx context.Context, id int64, at time.Time, secretPrefix string) error
	Credentials(ctx context.Context) ([]store.Credential, error)
	UpdateSettings(ctx context.Context, update store.SettingsUpdate) error
	LegacyAgentSettings(ctx context.Context) (map[string]string, error)
	ReceiveImage(ctx context.Context, img store.Image, r io.Reader, most int64) (*store.Upload, error)
	KeepImage(ctx context.Context, u *store.Upload, expectLast int64) (store.Image, error)
	TaskImages(ctx context.Context, taskID int64) ([]store.Image, error)
	OpenImage(ctx context.Context, taskID, id int64) (store.Image, *os.File, error)
	EditTask(ctx context.Context, taskID int64, e store.TaskEdit, expectLast int64) error
	CreateBatch(ctx context.Context, b store.Batch, appends []store.TaskAppend) (store.Batch, error)
	WriteBatch(ctx context.Context, id int64, w store.BatchWrite) (int64, error)
	Batch(ctx context.Context, id int64) (store.Batch, error)
	Batches(ctx context.Context, f store.BatchFilter) ([]store.Batch, error)
	TaskBatch(ctx context.Context, taskID int64) (store.BatchPlace, error)
	ImportIssue(ctx context.Context, im store.Import, t store.Task, first store.Event, w store.ImportWindow) (store.Import, bool, error)
	AppendKeeping(ctx context.Context, taskID, expectLast int64, uploads []*store.Upload, events []store.Event, usage []store.Usage) ([]store.Image, error)
	Imports(ctx context.Context) ([]store.Import, error)
	ImportOf(ctx context.Context, taskID int64) (store.Import, error)
	SetImportFault(ctx context.Context, id int64, fault string, at time.Time, w store.ImportWindow) error
	SetImportPage(ctx context.Context, id int64, page int, w store.ImportWindow) error
	ResetImportLook(ctx context.Context, id int64) error
}

// Loop carries out the actions Decide chooses, through a Runner.
type Loop struct {
	Store           Store
	Vault           *auth.Vault
	Runner          Runner
	Now             func() time.Time
	DataDir, Image  string
	UncheckedImage  bool                                           // an explicit replay image has no trusted credential path
	CodexConnection func(context.Context) (string, error)          // returns the active opaque binding
	Paused          func(taskID int64, selection *Selection) Pause // what other tasks' open stops mean for the task; nil: nothing

	finished sync.Map // task id to *finishedRow
}

// Run row outcomes besides the stop reasons that end a run.
const (
	RunExported  = "exported"
	RunFinished  = "finished"  // the run ended with its work over and no export: a merge came first, or a fix run changed nothing
	RunAbandoned = "abandoned" // the row's run was never claimed
)

// The loop's caps, per RunTask call. Hitting one is an error, not a stop.
const (
	maxActions   = 100 // decisions
	maxConflicts = 5   // claims lost in a row
	maxRepairs   = 100 // stale run rows ended
)

// defaultCaps bounds what Decide starts by itself: the continuations, the fix
// rounds after verify and after the review, the retries of a fault, the fix
// runs on a pull request's failed checks, and the runs on its reviewers' requests.
var defaultCaps = Caps{Continuations: 2, VerifyFixes: 2, ReviewFixes: 5, FaultRetries: 2, CIFixes: 2, CommentRuns: 3}

var (
	// ErrActionCap is returned when RunTask decides maxActions times and the task has neither rested nor waited.
	ErrActionCap = errors.New("engine: action cap reached")
	// ErrConflictCap is returned when maxConflicts claims in a row lose to another writer.
	ErrConflictCap = errors.New("engine: claim conflict cap reached")

	errNoVerifyResult = errors.New("the runner returned a verify result with no result")
)

const (
	actorEngine = "engine"
	actorRunner = "runner"
	actorAgent  = "agent"
	actorUser   = "user"
)

// progressActors are the progress types the loop records, with their actors.
// Any other type is dropped, so a runner cannot forge a claim or a result.
var progressActors = map[string]string{
	AgentStarted: actorRunner, AgentText: actorAgent, AgentTool: actorAgent, RateLimit: actorAgent, EgressDenied: actorRunner,
}

const maxProgressText = 2 << 10 // bytes kept of agent_text.text and agent_tool.summary

// recordTimeout bounds recording a runner call's result after ctx has ended.
const recordTimeout = 10 * time.Second

// endTimeout bounds a Release that removes volumes, and the end of the run's
// row, on a context that outlives the caller's.
const endTimeout = time.Minute

// RunTask decides and acts until the task rests (action none or watch) or
// waits, or ctx ends. It returns the final status. The caller keeps one live
// RunTask per task by holding the data-directory lock or a per-task lock: the
// compare-and-swap guards claims, not actions in flight.
func (l *Loop) RunTask(ctx context.Context, taskID int64) (Status, error) {
	p, stop, err := l.runningPass(ctx, taskID, nil)
	if err != nil {
		return "", err
	}
	defer stop()

	var status Status

	// Held errors never stop the loop; every return carries them.
	done := func(err error) (Status, error) { return status, errors.Join(err, p.held) }

	if err := p.repair(ctx); err != nil {
		return done(err)
	}

	conflicts := 0

	for range maxActions {
		v, err := p.view(ctx)
		if err != nil {
			return done(err)
		}

		status = StatusOf(v.Facts)
		a := Decide(v.Snapshot)

		switch a.Kind {
		case KindNone, KindWatch:
			return done(nil)
		case KindWait:
			// A waiting task holds no container. A stop's halt already released its run.
			if v.Facts.RunOpen && v.Facts.OpenStop == nil {
				return done(p.free(ctx, v.Task, v.run, KeepVolumes, ""))
			}

			return done(nil)
		}

		err = p.act(ctx, v, a)
		if errors.Is(err, store.ErrConflict) {
			if conflicts++; conflicts == maxConflicts {
				return done(fmt.Errorf("task %d: %w after %d lost claims", taskID, ErrConflictCap, conflicts))
			}

			continue
		}

		if err != nil {
			return done(err)
		}

		conflicts = 0
	}

	return done(fmt.Errorf("task %d: %w after %d actions", taskID, ErrActionCap, maxActions))
}

// pass is one RunTask call.
type pass struct {
	*Loop

	taskID int64
	mask   func(string) string
	held   error // an error that must not stop the loop, such as a failed Release
}

func (l *Loop) newPass(ctx context.Context, taskID int64) (*pass, error) {
	secrets, err := l.maskValues(ctx, taskID, nil)
	if err != nil {
		return nil, err
	}

	return &pass{Loop: l, taskID: taskID, mask: redact.New(secrets...)}, nil
}

// Work, review and screening can outlive several token rotations. Keep
// earlier values covered until the last event has been recorded.
func (l *Loop) runningPass(ctx context.Context, id int64, screen *Selection) (*pass, func(), error) {
	var (
		mu    sync.RWMutex
		added []string
		mask  func(string) string
	)

	add := func(values ...string) {
		mu.Lock()
		defer mu.Unlock()

		added = append(added, values...)
		mask = redact.New(added...)
	}

	stop := l.Vault.WatchRegistrations(add)

	secrets, err := l.maskValues(ctx, id, screen)
	if err != nil {
		stop()

		return nil, nil, err
	}

	add(secrets...)

	live := func(text string) string {
		mu.RLock()
		defer mu.RUnlock()

		return mask(text)
	}

	return &pass{Loop: l, taskID: id, mask: live}, stop, nil
}

// A screen has its own selection. For other actions the task's run, replay
// overrides, then instance defaults decide which credentials can be in use.
func (l *Loop) maskValues(ctx context.Context, taskID int64, screen *Selection) ([]string, error) {
	var harness string
	if screen != nil {
		harness = screen.Harness
	} else {
		var err error

		harness, err = l.maskHarness(ctx, taskID)
		if err != nil {
			return nil, err
		}
	}

	var exclude []string
	if harness == HarnessCodex {
		exclude = []string{SecretEndpointCredential}
	}

	secrets, err := l.Vault.Values(ctx, exclude...)
	if err != nil {
		return nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	return secrets, nil
}

// view is a snapshot with what the loop needs beside it.
type view struct {
	Snapshot

	run    store.Run     // the open run's row, while Facts.RunOpen
	events []store.Event // the task's events but the agent's progress
}

// openRun is a run row with the task and the config its runner calls use.
type openRun struct {
	task store.Task
	row  store.Run
	cfg  RunConfig
	kind ActionKind
}

// draft is an event before the loop stamps, encodes and masks it.
type draft struct {
	typ, actor string
	payload    any
}

// Snapshot reads the task as Decide sees it now.
func (l *Loop) Snapshot(ctx context.Context, taskID int64) (Snapshot, error) {
	s, _, err := l.snapshot(ctx, taskID, nil)

	return s, err
}

// batchReads keeps the batches one call read, by id, so that the tasks of a
// batch share one read of it and of its tasks' facts.
type batchReads map[int64]*BatchFact

// snapshot also returns the events it reduced. The newest event id is read
// first, so an event that lands after it makes the claim lose and be decided
// again. The task's batch comes from reads when it holds it, nil for none.
func (l *Loop) snapshot(ctx context.Context, taskID int64, reads batchReads) (Snapshot, []store.Event, error) {
	last, err := l.Store.LastEventID(ctx, taskID)
	if err != nil {
		return Snapshot{}, nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	events, err := l.Store.EventsOmitting(ctx, taskID, ProgressTypes...)
	if err != nil {
		return Snapshot{}, nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	t, err := l.Store.Task(ctx, taskID)
	if err != nil {
		return Snapshot{}, nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	pr, err := l.Store.Project(ctx, t.ProjectID)
	if err != nil {
		return Snapshot{}, nil, fmt.Errorf("task %d: project %d: %w", taskID, t.ProjectID, err)
	}

	sw, err := resolveSwitches(pr, t.Overrides)
	if err != nil {
		return Snapshot{}, nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	set, err := l.Store.Settings(ctx)
	if err != nil {
		return Snapshot{}, nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	facts := Reduce(events)
	pinned, bindErr := l.binding(ctx, facts, t.Overrides)
	set, selection, resolveErr := l.resolveSelection(ctx, set, t.Overrides, pinned)

	limits, err := readLimits(set, pr.Caps)
	if err != nil {
		return Snapshot{}, nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	// No account can be charged until the invalid choice has been corrected.
	if bindErr != nil || resolveErr != nil {
		limits.TaskMicroUSD, limits.DayMicroUSD = 0, 0
	}

	ciTimeout, err := CITimeout(set)
	if err != nil {
		return Snapshot{}, nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	ids, err := l.Store.TaskDeps(ctx, taskID)
	if err != nil {
		return Snapshot{}, nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	deps := make([]Dep, len(ids))

	for i, id := range ids {
		evs, err := l.Store.EventsOmitting(ctx, id, ProgressTypes...)
		if err != nil {
			return Snapshot{}, nil, fmt.Errorf("task %d: dependency %d: %w", taskID, id, err)
		}

		deps[i] = Dep{TaskID: id, Status: StatusOf(Reduce(evs))}
	}

	s := Snapshot{
		Selection: selection, selectionErr: errors.Join(bindErr, resolveErr),
		Task: t, Facts: facts, Deps: deps, Now: l.Now(), Switches: sw, Caps: defaultCaps, Limits: limits, LastEventID: last,
	}
	s.Watch.NoCI, s.Watch.CITimeout = pr.Forge.NoCI, ciTimeout

	if limits.capped() {
		if s.Spent, s.prices, err = l.spent(ctx, taskID, s.Facts.LastHumanEventID, set, s.Now); err != nil {
			return Snapshot{}, nil, fmt.Errorf("task %d: %w", taskID, err)
		}
	}

	if l.Paused != nil && s.selectionErr == nil {
		s.Pause = l.Paused(taskID, s.Selection)
	}

	if s.Batch, err = l.batchFact(ctx, taskID, s.Facts, reads); err != nil {
		return Snapshot{}, nil, fmt.Errorf("task %d: %w", taskID, err)
	}

	// The batch started with the publish switch on, and its tasks' changes are its pull request.
	if s.Batch != nil && s.Batch.StartedAt != nil {
		s.Switches.Publish = true
	}

	return s, events, nil
}

// batchFact is the task's batch, nil for none, with the task's own facts f.
func (l *Loop) batchFact(ctx context.Context, taskID int64, f Facts, reads batchReads) (*BatchFact, error) {
	place, err := l.Store.TaskBatch(ctx, taskID)
	if err != nil || place.BatchID == 0 {
		return nil, err
	}

	read := reads[place.BatchID]
	if read == nil {
		row, err := l.Store.Batch(ctx, place.BatchID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil // deleted since its place was read
		}

		if err != nil {
			return nil, err
		}

		if read, err = l.batchFacts(ctx, row); err != nil {
			return nil, err
		}

		if reads != nil {
			reads[place.BatchID] = read
		}
	}

	// The batch read may be older or newer than the place.
	i := slices.Index(read.Tasks, taskID)
	if i < 0 {
		return nil, nil
	}

	b := *read
	b.Position, b.Facts = i+1, slices.Clone(read.Facts)
	b.Facts[i] = f
	b.State = BatchStateOf(b.Batch, b.Facts)

	return &b, nil
}

// batchFacts reads the batch's tasks' facts.
func (l *Loop) batchFacts(ctx context.Context, row store.Batch) (*BatchFact, error) {
	var err error

	b := &BatchFact{Batch: row, Facts: make([]Facts, len(row.Tasks)), last: make([]int64, len(row.Tasks))}

	for i, task := range row.Tasks {
		if b.last[i], b.Facts[i], err = l.factsOf(ctx, task); err != nil {
			return nil, err
		}
	}

	b.State = BatchStateOf(row, b.Facts)

	return b, nil
}

func (p *pass) view(ctx context.Context) (view, error) {
	s, events, err := p.snapshot(ctx, p.taskID, nil)
	if err != nil {
		return view{}, err
	}

	v := view{Snapshot: s, events: events}

	if v.Facts.RunOpen {
		r, ok, err := p.Store.OpenRun(ctx, p.taskID)
		if err != nil {
			return view{}, fmt.Errorf("task %d: %w", p.taskID, err)
		}

		if !ok {
			return view{}, fmt.Errorf("task %d: the events hold a run open but no run row is open", p.taskID)
		}

		v.run = r
	}

	return v, nil
}

func hadRun(events []store.Event) bool {
	return slices.ContainsFunc(events, func(e store.Event) bool { return e.Type == RunStarted })
}

// repair makes the run rows follow the events. It ends the newest open row
// until that row is the run the events hold open, or no open row is left.
func (p *pass) repair(ctx context.Context) error {
	t, err := p.Store.Task(ctx, p.taskID)
	if err != nil {
		return fmt.Errorf("task %d: %w", p.taskID, err)
	}

	events, err := p.Store.Events(ctx, p.taskID, 0, 0)
	if err != nil {
		return fmt.Errorf("task %d: %w", p.taskID, err)
	}

	started, ended := map[int64]bool{}, map[int64]RunEndedPayload{}

	for _, e := range events {
		switch e.Type {
		case RunStarted:
			started[e.RunID] = true
		case RunEnded:
			ended[e.RunID] = decode[RunEndedPayload](e.Payload)
		}
	}

	for range maxRepairs {
		r, ok, err := p.Store.OpenRun(ctx, p.taskID)
		if err != nil {
			return fmt.Errorf("task %d: %w", p.taskID, err)
		}

		end, done := ended[r.ID]

		switch {
		case !ok || started[r.ID] && !done:
			return nil
		case done:
			// The run ended but was never released; an end that kept no home took it along.
			remove := RemoveAll
			if end.KeptHome {
				remove = RemoveRun
			}

			err = p.free(ctx, t, r, remove, end.Outcome)
		default:
			err = p.endRun(ctx, r, RunAbandoned)
		}

		if err != nil {
			return err
		}
	}

	return fmt.Errorf("task %d: more than %d stale run rows", p.taskID, maxRepairs)
}

func (p *pass) act(ctx context.Context, v view, a Action) error {
	// A stop, a finish and a clean build no run config, so a broken setting
	// cannot keep a person's cancel, or the ends that follow it, out of the
	// record. A ready-marking, a reply and a text's write run on a forge call's config.
	switch a.Kind {
	case KindStop:
		var run *store.Run
		if v.Facts.RunOpen {
			run = &v.run
		}

		return p.halt(ctx, v.LastEventID, v.Task, run, stopPayload(a), nil)
	case KindFinish:
		outcome := RunFinished
		if v.Facts.Exported {
			outcome = RunExported
		}

		if err := p.write(ctx, v.LastEventID, v.run.ID, nil,
			draft{RunEnded, actorEngine, RunEndedPayload{Outcome: outcome, Why: a.Why, KeptHome: true}}); err != nil {
			return err
		}

		return p.free(ctx, v.Task, v.run, RemoveRun, outcome)
	case KindClean:
		// The newest run's release removes the home before it is recorded: one that
		// fails records nothing, so the clean is done again, and a release of nothing succeeds.
		ref, err := p.ref(ctx, v.Task, store.Run{ID: v.Facts.LastRun})
		if err != nil {
			return err
		}

		if err := p.Runner.Release(ctx, ref, RemoveAll); err != nil {
			return fmt.Errorf("task %d: release run %d: %w", p.taskID, ref.RunID, err)
		}

		return p.write(ctx, v.LastEventID, ref.RunID, nil, draft{HomeRemoved, actorEngine, HomeRemovedPayload{Why: a.Why}})
	case KindReady:
		return p.ready(ctx, v, a)
	case KindReply:
		return p.reply(ctx, v, a)
	case KindDescribe:
		return p.describe(ctx, v, a)
	}

	row := v.run

	if a.NewRun {
		reason := a.Reason
		if reason == "" {
			reason = "initial"
			if hadRun(v.events) {
				reason = "retry"
			}
		}

		var err error
		if row, err = p.Store.CreateRun(ctx, store.Run{TaskID: p.taskID, Reason: reason, StartedAt: p.Now()}); err != nil {
			return fmt.Errorf("task %d: %w", p.taskID, err)
		}
	}

	o, err := p.open(ctx, v.Snapshot, row, a.Kind)
	if err != nil {
		return p.unconfigured(ctx, v, a, &row, err)
	}

	// A fix run works on the pull request's branch from its head: the open
	// run's, or for a new run the head it is about to record.
	head := v.Facts.RunHead
	if a.NewRun && v.Facts.PR != nil {
		head = v.Facts.PR.Head
	}

	if head != "" {
		o.cfg.Repo.Head, o.cfg.Repo.Branch = head, v.Facts.PR.Branch
	}

	if v.Batch != nil {
		if err := p.member(ctx, v, &o.cfg); err != nil {
			return p.unconfigured(ctx, v, a, &row, err)
		}
	}

	if v.Limits.capped() {
		b := &o.cfg.Budget
		b.Capped, b.MicroUSD, b.Prices = true, moneyLeft(v.Snapshot), v.prices
	}

	if err := p.images(ctx, a.Kind, &o.cfg); err != nil {
		return p.unconfigured(ctx, v, a, &row, err)
	}

	if a.Kind == KindPrepare {
		return p.prepare(ctx, v, a, o)
	}

	// From the record, so a runner that restarted never reads the workspace
	// an agent may have changed to learn them again.
	o.cfg.Ecosystems = v.Facts.Ecosystems

	switch a.Kind {
	case KindWork:
		return p.work(ctx, v, a, o)
	case KindVerify:
		return p.verify(ctx, v, a, o)
	case KindReview:
		return p.review(ctx, v, a, o)
	case KindExport:
		return p.export(ctx, v, a, o)
	case KindPublish:
		return p.publish(ctx, v, a, o)
	}

	return fmt.Errorf("task %d: no handler for action %q", p.taskID, a.Kind)
}

func (p *pass) open(ctx context.Context, s Snapshot, row store.Run, kind ActionKind) (openRun, error) {
	if s.selectionErr != nil {
		return openRun{}, s.selectionErr
	}

	t := s.Task

	cfg, err := p.buildRunConfig(ctx, t, row, t.Overrides, s.Selection, kind)
	p.maskCredential(cfg.Endpoint.Credential)

	return openRun{task: t, row: row, cfg: cfg, kind: kind}, err
}

// A credential can rotate after the pass began.
func (p *pass) maskCredential(secret string) {
	if secret != "" && p.mask(secret) == secret {
		previous, fresh := p.mask, redact.New(secret)
		p.mask = func(text string) string { return fresh(previous(text)) }
	}
}

// images gives a work or review action, whose sessions alone read the task's
// images, their bytes, and keeps a prepare, a work or a review from a task
// whose images hold more than TaskImagesMaxBytes, as no session of it could start.
func (p *pass) images(ctx context.Context, kind ActionKind, c *RunConfig) error {
	switch kind {
	case KindPrepare:
		held, err := imagesOver(ctx, p.Store, p.taskID)
		if err == nil && held != "" {
			err = imagesFull(held)
		}

		return err
	case KindWork, KindReview:
		images, err := p.taskImages(ctx, p.taskID)
		c.Task.Images = images

		return err
	}

	return nil
}

// unconfigured stops a task whose run config cannot be built, as a runner
// fault does, so a person fixes the cause and retries; one whose images hold
// more than TaskImagesMaxBytes stops as images, which no retry clears while
// they do. The stop is claimed like an action. An open run keeps its volumes.
// A new run's row is abandoned and the stop carries no run, as does the stop
// of an action that runs with no run open, whose run is nil.
func (p *pass) unconfigured(ctx context.Context, v view, a Action, run *store.Run, cause error) error {
	sp := StoppedPayload{
		Reason: StopSandbox, Explanation: line(p.mask("The run cannot be configured: " + cause.Error())), Action: ClearRetry,
		Detail: cause.Error(),
	}

	// Before the first run there is no account to pause. A missing login
	// needs the owner, so don't spend the sandbox's automatic retries.
	if a.NewRun && v.Facts.LastRun == 0 && errors.Is(cause, errLoginRequired) {
		sp.Reason = StopEnvironment
	}

	if full, ok := errors.AsType[imagesFull](cause); ok {
		way := "Cancel the task"
		if v.Batch != nil {
			way = "Skip the task in its batch, or finish or cancel the batch"
		}

		sp = StoppedPayload{Reason: StopImages, Action: ClearRetry, Explanation: "The task's images " + full.hold() +
			". " + way + ", then restore it to a draft, remove images and start it again."}
	}

	if a.NewRun {
		if err := p.endRun(ctx, *run, RunAbandoned); err != nil {
			return fmt.Errorf("%w (abandoning after: %v)", err, cause)
		}

		run = nil
	}

	return p.halt(ctx, v.LastEventID, v.Task, run, sp, nil)
}

// abandon ends a new run row whose claim was never written, then returns cause.
// A failed end replaces cause, so a lost claim is not retried over an open row.
func (p *pass) abandon(ctx context.Context, a Action, row store.Run, cause error) error {
	if !a.NewRun {
		return cause
	}

	if err := p.endRun(ctx, row, RunAbandoned); err != nil {
		return fmt.Errorf("%w (abandoning after: %v)", err, cause)
	}

	return cause
}

func (p *pass) prepare(ctx context.Context, v view, a Action, o openRun) error {
	claim := []draft{{PrepareStarted, actorEngine, PrepareStartedPayload{Why: a.Why}}}
	if a.NewRun {
		start := RunStartedPayload{Selection: v.Selection, Reason: o.row.Reason, Head: o.cfg.Repo.Head, Requests: a.Requests, Start: o.cfg.Repo.Start}
		if v.Task.ReplayID != 0 {
			start.Image = o.cfg.Image
		}

		// Redaction also masks map keys. Never let a masked choice turn a new
		// session into a legacy run or change the model used on its next action.
		raw, err := p.encode(start)
		if err != nil {
			return p.abandon(ctx, a, o.row, err)
		}

		if saved := decode[RunStartedPayload](raw).Selection; saved == nil || *saved != *v.Selection {
			return p.unconfigured(ctx, v, a, &o.row, errors.New("a secret overlaps the session settings, change the conflicting secret or model before retrying"))
		}

		claim = slices.Insert(claim, 0, draft{RunStarted, actorEngine, start})
	}

	if err := p.claim(ctx, v, o, claim...); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return p.abandon(ctx, a, o.row, err)
		}

		return err
	}

	res, err := p.Runner.Prepare(ctx, o.cfg)
	if err != nil {
		return p.fault(ctx, o, 0, nil, err)
	}

	// A failed baseline is an environment stop even when the runner names no step.
	if res.FailedStep == "" && res.Baseline == ResultFailed {
		res.FailedStep = "baseline"
	}

	if res.FailedStep != "" {
		return p.result(ctx, o, nil, draft{PrepareFailed, actorRunner, PrepareFailedPayload{Step: res.FailedStep, Output: res.Output}})
	}

	// Set before prepared is written, so a crash in between redoes the prepare.
	if b := v.Batch; b != nil && b.BaseCommit == "" && res.BaseCommit != "" {
		if err := p.setBatchBase(ctx, b.ID, res.BaseCommit); err != nil {
			return err
		}
	}

	if res.BaseCommit != "" && res.BaseCommit != v.Task.BaseCommit {
		if err := p.setBaseCommit(ctx, res.BaseCommit, v.Batch != nil); err != nil {
			return err
		}
	}

	// A verified baseline is stored before prepared is written, so the next task
	// at this commit reuses it. A replay's shadow verified an old commit.
	if res.Baseline == ResultPassed && o.task.ReplayID == 0 {
		if err := p.setBaseline(ctx, o.task.ProjectID, res.BaseCommit); err != nil {
			return err
		}
	}

	return p.result(ctx, o, nil, draft{Prepared, actorRunner, PreparedPayload{
		BaseCommit: res.BaseCommit, Tools: res.Tools, IgnoredTools: res.IgnoredTools, Ecosystems: res.Ecosystems,
		NodeManifests: res.NodeManifests, Baseline: res.Baseline,
	}})
}

func (p *pass) setBaseline(ctx context.Context, projectID int64, commit string) error {
	ctx, cancel := recording(ctx)
	defer cancel()

	pr, err := p.Store.Project(ctx, projectID)
	if err == nil {
		pr.Baseline = &store.Baseline{Commit: commit, Passed: true, At: p.Now()}
		err = p.Store.UpdateProject(ctx, pr)
	}

	if err != nil {
		return fmt.Errorf("task %d: baseline: %w", p.taskID, err)
	}

	return nil
}

// setBaseCommit records the prepare's base commit on the task's row: once for a
// plain task, and for a task of a batch, whose commit is the batch's, whenever
// the row holds another.
func (p *pass) setBaseCommit(ctx context.Context, commit string, member bool) error {
	ctx, cancel := recording(ctx)
	defer cancel()

	t, err := p.Store.Task(ctx, p.taskID)
	if err == nil && t.BaseCommit != commit && (t.BaseCommit == "" || member) {
		t.BaseCommit = commit
		err = p.Store.UpdateTask(ctx, t)
	}

	if err != nil {
		return fmt.Errorf("task %d: base commit: %w", p.taskID, err)
	}

	return nil
}

// setBatchBase writes the batch's base commit while it has none, which is the
// commit its first task's first prepare resolved.
func (p *pass) setBatchBase(ctx context.Context, id int64, commit string) error {
	ctx, cancel := recording(ctx)
	defer cancel()

	for range maxConflicts {
		b, err := p.Store.Batch(ctx, id)
		if err != nil || b.BaseCommit != "" {
			return err
		}

		if _, err := p.Store.WriteBatch(ctx, id, store.BatchWrite{Version: b.Version, BaseCommit: &commit}); !errors.Is(err, store.ErrConflict) {
			return err
		}
	}

	return fmt.Errorf("task %d: batch %d's base commit: %w", p.taskID, id, ErrConflictCap)
}

// work starts or resumes the task's session. A fresh action uses role strong.
func (p *pass) work(ctx context.Context, v view, a Action, o openRun) error {
	f := v.Facts
	w := WorkRequest{
		Mode: a.WorkMode, SessionID: f.SessionID, Resume: f.SessionID != "" && !a.Fresh,
		Role: cmp.Or(f.Role, RoleWork),
	}

	if q := f.pending; q != nil && q.request.Role != RoleReview {
		w = q.request
	} else if f.retryWork != nil && w.Mode == ModeContinue && w.SessionID == f.retryWork.SessionID {
		w = *f.retryWork
	} else {
		if a.Fresh {
			w.Role = RoleStrong
		}

		if !w.Resume {
			w.SessionID = NewSessionID()
		}

		w = f.withInput(w)
	}

	o.cfg.Agent.MaxTurns, o.cfg.Agent.Timeout = left(v.Snapshot)
	o.cfg.claimInference(f, w.Role, w.SessionID)

	if err := p.claim(ctx, v, o, draft{SessionStarted, actorEngine, SessionStartedPayload{
		Claim: o.cfg.Claim,
		Mode:  w.Mode, SessionID: w.SessionID, Resume: w.Resume, Automatic: a.Automatic, Role: w.Role, Why: a.Why,
	}}); err != nil {
		return err
	}

	if o.row.SessionID != w.SessionID {
		o.row.SessionID = w.SessionID
		if err := p.Store.UpdateRun(ctx, o.row); err != nil {
			return fmt.Errorf("task %d: run %d session: %w", p.taskID, o.row.ID, err)
		}
	}

	add, stop := p.progress(ctx, o.row.ID)
	res, err := p.Runner.Work(ctx, o.cfg, w, add)
	p.hold(stop())

	if countErr := p.reconcileTurns(ctx, o.cfg.Claim, &res.Turns); countErr != nil {
		return countErr
	}

	if err != nil {
		return p.fault(ctx, o, res.Turns, runUsage(o.row.ID, res.Usage), err)
	}

	// A failed history lookup says nothing about the admitted turn. Retrying
	// must check that turn again before another prompt can be sent.
	if o.cfg.RecoverAdmitted && (res.Outcome == OutcomeTimeout || res.Outcome == OutcomeCrashed) {
		res.Outcome = OutcomeRecovery
	}

	return p.result(ctx, o, runUsage(o.row.ID, res.Usage), draft{SessionEnded, actorRunner, SessionEndedPayload{
		Outcome: res.Outcome, Title: res.Title, Summary: res.Summary, Assumptions: res.Assumptions,
		Questions: res.Questions, SuggestedAnswers: res.SuggestedAnswers, WhereToLook: res.WhereToLook, Changed: res.Changed,
		Turns: res.Turns, CostEstimateUSD: res.CostEstimateUSD, CostMissing: res.CostMissing || o.unpriced(res.Turns, res.Usage), ResetsAt: res.ResetsAt,
		Detail: res.Detail, HeadCommit: res.HeadCommit,
	}})
}

// Capture the inputs as of the first claim, before another PR observation
// can change the set or contents of the comments.
func (f Facts) withInput(w WorkRequest) WorkRequest {
	switch w.Mode {
	case ModeFixVerify:
		w.Detail = f.LastVerifyOutput
	case ModeAnswer:
		if f.Resumed != nil {
			w.Detail = f.Resumed.Answer
		}
	case ModeFixReview:
		w.Findings = f.Review.Open
	case ModeComments:
		if f.PR != nil && f.PR.Seen != nil {
			w.Comments = requested(f.PR.Seen, f.RunRequests)
		}
	}

	return w
}

// requested is the requests seen holds that ids name, in seen's order, from
// the record and never from a fresh look: masked already, and not masked again.
func requested(seen *Observation, ids []string) []Comment {
	var out []Comment

	for _, c := range seen.Comments {
		if slices.Contains(ids, c.ID) {
			out = append(out, c)
		}
	}

	return out
}

// runUsage is a session's usage rows, each carrying the run's id.
func runUsage(runID int64, usage []store.Usage) []store.Usage {
	out := make([]store.Usage, len(usage))
	for i, u := range usage {
		u.RunID = runID
		out[i] = u
	}

	return out
}

// progress returns the callback a session reports through, which may be called
// from any goroutine, and a stop that closes it and returns its first append
// error. Holding the lock across each append keeps progress before the result.
func (p *pass) progress(ctx context.Context, runID int64) (add func(Progress), stop func() error) {
	var (
		mu     sync.Mutex
		closed bool
		first  error
	)

	add = func(pr Progress) {
		mu.Lock()
		defer mu.Unlock()

		if closed {
			return
		}

		if err := p.recordProgress(ctx, runID, pr); err != nil && first == nil {
			first = err
		}
	}

	stop = func() error {
		mu.Lock()
		defer mu.Unlock()

		closed = true

		return first
	}

	return add, stop
}

func (p *pass) recordProgress(ctx context.Context, runID int64, pr Progress) error {
	actor, ok := progressActors[pr.Type]
	if !ok {
		return nil
	}

	payload, err := progressPayload(pr, p.mask)
	if err != nil {
		return fmt.Errorf("task %d: progress %s: %w", p.taskID, pr.Type, err)
	}

	return p.write(ctx, -1, runID, nil, draft{pr.Type, actor, payload})
}

// progressPayload reads a progress value as its event's payload struct, so only
// that struct's fields are kept. Text is masked before it is cut, so a cut
// cannot leave the head of a secret behind.
func progressPayload(pr Progress, mask func(string) string) (any, error) {
	switch pr.Type {
	case AgentStarted:
		v, err := retype[AgentStartedPayload](pr.Payload)
		v.Version = clip(mask(v.Version), 128)

		return v, err
	case AgentText:
		v, err := retype[AgentTextPayload](pr.Payload)
		v.Text = clip(mask(v.Text), maxProgressText)

		return v, err
	case AgentTool:
		v, err := retype[AgentToolPayload](pr.Payload)
		v.Summary = clip(mask(v.Summary), maxProgressText)

		return v, err
	case RateLimit:
		v, err := retype[RateLimitPayload](pr.Payload)

		return v, err
	default:
		v, err := retype[EgressDeniedPayload](pr.Payload)

		return v, err
	}
}

func retype[T any](v any) (T, error) {
	var out T

	raw, err := json.Marshal(v)
	if err != nil {
		return out, err
	}

	err = json.Unmarshal(raw, &out)

	return out, err
}

// clip cuts s to at most n bytes without splitting a UTF-8 sequence.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}

	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}

	return s[:n]
}

func (p *pass) verify(ctx context.Context, v view, a Action, o openRun) error {
	if err := p.claim(ctx, v, o, draft{VerifyStarted, actorEngine, VerifyStartedPayload{Why: a.Why}}); err != nil {
		return err
	}

	if v.Facts.Session == nil || v.Facts.Session.HeadCommit == "" {
		return p.fault(ctx, o, 0, nil, errors.New("the session has no frozen commit to verify, check the runner and restore the task to a draft"))
	}

	o.cfg.Verify.Commit = v.Facts.Session.HeadCommit

	res, err := p.Runner.Verify(ctx, o.cfg)
	if err == nil && res.Result == "" {
		err = errNoVerifyResult
	}

	if err != nil {
		return p.fault(ctx, o, 0, nil, err)
	}

	return p.result(ctx, o, nil, draft{VerifyEnded, actorRunner, VerifyEndedPayload{
		Result: res.Result, Command: res.Command, ExitCode: res.ExitCode, Output: res.Output,
		DurationMS: res.Duration.Milliseconds(),
	}})
}

func (p *pass) export(ctx context.Context, v view, a Action, o openRun) error {
	// Decide exports only after an ended session, so Session is set.
	s := v.Facts.Session

	if err := p.claim(ctx, v, o, draft{ExportStarted, actorEngine, ExportStartedPayload{Why: a.Why}}); err != nil {
		return err
	}

	res, err := p.Runner.Export(ctx, o.cfg, s.HeadCommit)
	if err != nil {
		return p.fault(ctx, o, 0, nil, err)
	}

	if res.Problem != "" {
		return p.halt(ctx, -1, o.task, &o.row, StoppedPayload{
			Reason: StopAgentError, Explanation: lineOr(p.mask(res.Problem), "Exporting the change failed."), Action: ClearRetry,
			Detail: res.Problem,
		}, nil)
	}

	// A failed write is not a stop: the claim stays pending and the next RunTask exports again.
	dir := filepath.Join(p.DataDir, "artifacts", strconv.FormatInt(p.taskID, 10), strconv.FormatInt(o.row.ID, 10))

	diff, err := writeArtifact(dir, "diff.patch", res.Diff)
	if err != nil {
		return fmt.Errorf("task %d: export: %w", p.taskID, err)
	}

	bundle, err := writeArtifact(dir, "task.bundle", res.Bundle)
	if err != nil {
		return fmt.Errorf("task %d: export: %w", p.taskID, err)
	}

	return p.result(ctx, o, nil, draft{Exported, actorRunner, ExportedPayload{
		HeadCommit: res.HeadCommit, DiffPath: diff, BundlePath: bundle, FilesChanged: res.FilesChanged, DiffStat: res.DiffStat,
		Flagged: Flag(res.Files),
	}})
}

// writeArtifact writes data to dir/name, replacing a file a repeated export
// left, and returns the file's path.
func writeArtifact(dir, name string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}

	path := filepath.Join(dir, name)

	return path, os.WriteFile(path, data, 0o600)
}

func (o openRun) unpriced(turns int, usage []store.Usage) bool {
	return o.cfg.Harness == HarnessCodex && (turns > 0 || len(usage) > 0)
}

// fault records a runner error as a sandbox stop, with the usage of the
// session it cut. While ctx is done the error is not a fault: the usage is kept
// on a session_cut event, the claim stays pending and the next RunTask redoes it.
func (p *pass) fault(ctx context.Context, o openRun, turns int, usage []store.Usage, cause error) error {
	session := o.kind == KindWork || o.kind == KindReview

	missing := o.unpriced(turns, usage)
	if err := ctx.Err(); err != nil {
		if !session && len(usage) == 0 {
			return err
		}

		cut := SessionCutPayload{Turns: turns, CostMissing: missing}
		if werr := p.result(ctx, o, usage, draft{SessionCut, actorRunner, cut}); werr != nil {
			return errors.Join(err, werr)
		}

		return err
	}

	// An action that runs with no run open stops with no run to release.
	var run *store.Run
	if o.row.ID != 0 {
		run = &o.row
	}

	return p.halt(ctx, -1, o.task, run, StoppedPayload{
		Reason: StopSandbox, Explanation: line(p.mask("The runner failed: " + cause.Error())), Action: ClearRetry,
		Detail: cause.Error(), CostMissing: missing, SessionCut: session,
	}, usage)
}

func stopPayload(a Action) StoppedPayload {
	return StoppedPayload{Reason: a.Stop, Explanation: a.Explain, Action: a.Clear, ResetsAt: a.ResetsAt, NextCheck: a.NextCheck, Fault: a.Fault, Why: a.Why}
}

// halt records a stop and usage tied to it, with the run's end when the stop
// ends it, then releases the run. run is nil when no run is open. A stop that
// is a runner call's result passes expectLast -1 and is recorded even after ctx ends.
func (p *pass) halt(ctx context.Context, expectLast int64, t store.Task, run *store.Run, sp StoppedPayload, usage []store.Usage) error {
	// A sandbox stop keeps the run, so a retry redoes the cut action on its
	// volumes. A takeover ends it: its export cannot descend from the head a retry takes back.
	ends := sp.Reason == StopCancelled || sp.Reason == StopEnvironment || sp.Reason == StopTakenOver
	drafts := []draft{{Stopped, actorEngine, sp}}

	var runID int64

	if run != nil {
		runID = run.ID

		if ends {
			drafts = append(drafts, draft{RunEnded, actorEngine, RunEndedPayload{Outcome: sp.Reason, KeptHome: true}})
		}
	}

	wctx := ctx

	if expectLast < 0 {
		var cancel context.CancelFunc

		wctx, cancel = recording(ctx)
		defer cancel()
	}

	if err := p.write(wctx, expectLast, runID, usage, drafts...); err != nil {
		return err
	}

	if run == nil {
		return nil
	}

	if !ends {
		return p.free(ctx, t, *run, KeepVolumes, "")
	}

	return p.free(ctx, t, *run, RemoveRun, sp.Reason)
}

// ref names a run for Release from the task, the row, the loop's image and the
// instance id, so a broken setting or secret cannot keep a run's containers.
func (l *Loop) ref(ctx context.Context, t store.Task, row store.Run) (RunRef, error) {
	set, err := l.Store.Settings(ctx)
	if err != nil {
		return RunRef{}, fmt.Errorf("task %d: release run %d: %w", t.ID, row.ID, err)
	}

	return RunRef{InstanceID: set["instance_id"], Image: l.Image, TaskID: t.ID, RunID: row.ID, ProjectID: t.ProjectID}, nil
}

// ReleaseOpenRun stops the containers of the task's open run and keeps its
// volumes, so the next RunTask carries on in them after a RunTask was cut short.
func (l *Loop) ReleaseOpenRun(ctx context.Context, taskID int64) error {
	t, err := l.Store.Task(ctx, taskID)
	if err != nil {
		return fmt.Errorf("task %d: %w", taskID, err)
	}

	row, ok, err := l.Store.OpenRun(ctx, taskID)
	if err != nil || !ok {
		return err
	}

	ref, err := l.ref(ctx, t, row)
	if err != nil {
		return err
	}

	if err := l.Runner.Release(ctx, ref, KeepVolumes); err != nil {
		return fmt.Errorf("task %d: release run %d: %w", taskID, row.ID, err)
	}

	return nil
}

// free stops a run's containers and removes what remove names, then ends the
// run's row with outcome unless that is "". A Release error is held so the row
// is still ended. A run's end is recorded already, so what it removes is
// carried out past ctx's end, or the record would hold what never happened.
func (p *pass) free(ctx context.Context, t store.Task, row store.Run, remove Remove, outcome string) error {
	if remove != KeepVolumes {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), endTimeout)
		defer cancel()
	}

	ref, err := p.ref(ctx, t, row)
	if err != nil {
		return err
	}

	relErr := p.Runner.Release(ctx, ref, remove)
	if relErr != nil {
		relErr = fmt.Errorf("task %d: release run %d: %w", p.taskID, row.ID, relErr)
	}

	if outcome != "" {
		if err := p.endRun(ctx, row, outcome); err != nil {
			return errors.Join(err, relErr)
		}
	}

	p.hold(relErr)

	return nil
}

// hold keeps an error RunTask returns without stopping for it.
func (p *pass) hold(err error) {
	if err != nil {
		p.held = errors.Join(p.held, err)
	}
}

func (p *pass) endRun(ctx context.Context, r store.Run, outcome string) error {
	at := p.Now()
	r.Outcome, r.EndedAt = outcome, &at

	if err := p.Store.UpdateRun(ctx, r); err != nil {
		return fmt.Errorf("task %d: end run %d: %w", p.taskID, r.ID, err)
	}

	return nil
}

// claim writes an action's first events if no event came since the snapshot.
// A lost claim returns an error wrapping store.ErrConflict.
func (p *pass) claim(ctx context.Context, v view, o openRun, drafts ...draft) error {
	return p.write(ctx, v.LastEventID, o.row.ID, nil, drafts...)
}

func (p *pass) result(ctx context.Context, o openRun, usage []store.Usage, drafts ...draft) error {
	ctx, cancel := recording(ctx)
	defer cancel()

	return p.write(ctx, -1, o.row.ID, usage, drafts...)
}

// recording returns a context for recording a runner call's result. It ignores
// ctx's end, so a result that came back is kept and its action not redone.
func recording(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
}

// write appends drafts as one Append. Every event goes through here, so every
// payload is masked before it reaches the record.
func (p *pass) write(ctx context.Context, expectLast, runID int64, usage []store.Usage, drafts ...draft) error {
	events, err := p.events(p.taskID, runID, drafts...)
	if err != nil {
		return err
	}

	if _, err := p.Store.Append(ctx, p.taskID, expectLast, events, usage); err != nil {
		return fmt.Errorf("task %d: append %s: %w", p.taskID, drafts[0].typ, err)
	}

	return nil
}

// events stamps, encodes and masks drafts as events of the task, for an
// Append or a write to a batch.
func (p *pass) events(taskID, runID int64, drafts ...draft) ([]store.Event, error) {
	events := make([]store.Event, len(drafts))

	for i, d := range drafts {
		payload, err := p.encode(d.payload)
		if err != nil {
			return nil, fmt.Errorf("task %d: encode %s: %w", taskID, d.typ, err)
		}

		events[i] = store.Event{TaskID: taskID, RunID: runID, At: p.Now(), Type: d.typ, Actor: d.actor, Payload: payload}
	}

	return events, nil
}

// encode marshals a payload and masks every string in it, map keys included.
// Masking decoded values means JSON escaping cannot hide a secret.
func (p *pass) encode(payload any) (json.RawMessage, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}

	return json.Marshal(maskValue(v, p.mask))
}

func maskValue(v any, mask func(string) string) any {
	switch x := v.(type) {
	case string:
		return mask(x)
	case []any:
		for i, e := range x {
			x[i] = maskValue(e, mask)
		}
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[mask(k)] = maskValue(e, mask)
		}

		return out
	}

	return v
}

// NewSessionID returns a version 4 UUID.
func NewSessionID() string {
	var b [16]byte

	_, _ = rand.Read(b[:]) // rand.Read never returns an error
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80

	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
