package engine

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/mhersson/cavu/internal/store"
)

// View is what a person reads about a task, which the API and MCP serve as it
// is. Its lists are never nil, so they go out as [], never null.
type View struct {
	ID            int64        `json:"id"`
	Project       string       `json:"project"`
	Title         string       `json:"title"`
	Body          string       `json:"body"`
	Images        []Image      `json:"images"`
	Requester     string       `json:"requester"`
	CreatedAt     time.Time    `json:"created_at"`
	Status        Status       `json:"status"`
	Batch         *Place       `json:"batch"`
	Restore       string       `json:"restore,omitempty"`
	LastEventID   int64        `json:"last_event_id,omitempty"`
	NeedsYou      bool         `json:"needs_you"`
	Needs         string       `json:"needs"`
	NeedsYouSince *time.Time   `json:"needs_you_since"`
	Waiting       string       `json:"waiting"`
	WaitingUntil  *time.Time   `json:"waiting_until"`
	Dependencies  []Dep        `json:"dependencies"`
	Stop          *Stop        `json:"stop"`
	Questions     []Question   `json:"questions"`
	Review        *Review      `json:"review"`
	PullRequest   *PullRequest `json:"pull_request"`
	Change        *Change      `json:"change"`
	Agent         *AgentView   `json:"agent,omitempty"`
	Turns         int          `json:"turns"`
	DurationMS    int64        `json:"duration_ms"`
	Estimate
	Usage  []UsageRow `json:"usage"`
	Budget Budget     `json:"budget"`
	Issue  *IssueView `json:"issue"`
}

// IssueView is the issue a task was imported from, and its screen, as a person
// sees it. Screen is one of the Import states; Trigger is a flag's; Failures
// counts the newest screens in a row that gave no verdict, and Failure says why
// the newest of them gave none.
type IssueView struct {
	Number    int    `json:"number"`
	URL       string `json:"url"`
	Screen    string `json:"screen"`
	Screening bool   `json:"screening"`
	Trigger   string `json:"trigger"`
	Failures  int    `json:"failures"`
	Failure   string `json:"failure"`
}

// issueOf is the view of the task's issue, nil for a task not imported from one.
func issueOf(f Facts) *IssueView {
	im := f.Import
	if im == nil {
		return nil
	}

	return &IssueView{
		Number: im.Number, URL: im.URL, Screen: im.State, Screening: im.Screening, Trigger: im.Trigger, Failures: im.Failures, Failure: im.Failure,
	}
}

// Place is a task's place in its batch as a person sees it.
type Place struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Position int    `json:"position"` // from 1
	Size     int    `json:"size"`
}

// Image is one image of a task as a person sees it.
type Image struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

// Stop is a task's open stop as a person sees it.
type Stop struct {
	Reason      string     `json:"reason"`
	Explanation string     `json:"explanation"`
	Action      string     `json:"action"`
	ResetsAt    *time.Time `json:"resets_at"`
	NextCheck   *time.Time `json:"next_check,omitempty"`
}

// Question is one question the agent asked, with the answer it would assume.
type Question struct {
	Question        string `json:"question"`
	SuggestedAnswer string `json:"suggested_answer"`
}

// Review is the newest run's review as a person sees it: the fix rounds after
// its findings, why it gave no verdict, and the findings left open and minor.
type Review struct {
	Rounds int       `json:"rounds"`
	Failed string    `json:"failed"`
	Open   []Finding `json:"open"`
	Minor  []Finding `json:"minor"`
}

// Change is the change a task shows. Its files' paths are the host's, which
// the command line prints and the API keeps to itself.
type Change struct {
	HeadCommit   string   `json:"head_commit"`
	FilesChanged int      `json:"files_changed"`
	DiffStat     []string `json:"diff_stat"`
	Flagged      Flagged  `json:"flagged"`
	DiffPath     string   `json:"-"`
	BundlePath   string   `json:"-"`
}

// AgentView describes the roles claimed for a run, without its account binding.
type AgentView struct {
	Harness      string `json:"harness"`
	Model        string `json:"model"`
	Effort       string `json:"effort,omitempty"`
	ReviewModel  string `json:"model_review"`
	ReviewEffort string `json:"effort_review,omitempty"`
	StrongModel  string `json:"model_strong"`
	StrongEffort string `json:"effort_strong,omitempty"`
}

func agentOf(s Snapshot) *AgentView {
	if s.Facts.LastRun == 0 || s.Selection == nil || s.Selection.Model == "" {
		return nil
	}

	a := s.Selection

	return &AgentView{
		Harness: a.Harness, Model: a.Model, Effort: a.Effort,
		ReviewModel: a.ReviewModel, ReviewEffort: a.ReviewEffort,
		StrongModel: a.StrongModel, StrongEffort: a.StrongEffort,
	}
}

// UsageRow is a task's usage of one model as one source counted it.
type UsageRow struct {
	Source          string  `json:"source"`
	Model           string  `json:"model"`
	Input           int64   `json:"input"`
	Output          int64   `json:"output"`
	CacheRead       int64   `json:"cache_read"`
	CacheWrite      int64   `json:"cache_write"`
	CostEstimateUSD float64 `json:"cost_estimate_usd"`
}

// Estimate is the known subtotal and the sessions it leaves out.
type Estimate struct {
	CostEstimateUSD     float64 `json:"cost_estimate_usd"`
	CostMissingSessions int     `json:"cost_missing_sessions"`
	CostUnavailable     bool    `json:"cost_unavailable,omitempty"`
}

// EstimateOf distinguishes a missing estimate from a known zero.
func EstimateOf(usd float64, missing int) Estimate {
	return Estimate{CostEstimateUSD: usd, CostMissingSessions: missing, CostUnavailable: missing > 0 && usd == 0}
}

func (e *Estimate) addCost(usage []store.Usage, missing int) {
	for _, u := range usage {
		if u.Source == "subscription" {
			// A screen or interruption can have usage without a cost_missing event.
			missing = max(1, missing)
		} else {
			e.CostEstimateUSD += u.CostEstimateUSD
		}
	}

	*e = EstimateOf(e.CostEstimateUSD, e.CostMissingSessions+missing)
}

// Budget is what the task used since a person last acted, of what it may. The
// money of a cap is left out unless that cap is in force, so that it never
// shows a limit nobody set.
type Budget struct {
	Turns      int      `json:"turns"`
	MaxTurns   int      `json:"max_turns"`
	Minutes    int      `json:"minutes"`
	MaxMinutes int      `json:"max_minutes"`
	USD        *float64 `json:"usd,omitempty"`
	MaxUSD     *float64 `json:"max_usd,omitempty"`
	DayUSD     *float64 `json:"day_usd,omitempty"`
	MaxDayUSD  *float64 `json:"max_day_usd,omitempty"`
}

// Row is a task in a list.
type Row struct {
	ID               int64      `json:"id"`
	Project          string     `json:"project"`
	Title            string     `json:"title"`
	Status           Status     `json:"status"`
	NeedsYou         bool       `json:"needs_you"`
	Needs            string     `json:"needs"`
	NeedsYouSince    *time.Time `json:"needs_you_since"`
	StopReason       string     `json:"stop_reason"`
	Waiting          string     `json:"waiting"`
	WaitingUntil     *time.Time `json:"waiting_until"`
	PullRequestReady bool       `json:"pull_request_ready"`
	CreatedAt        time.Time  `json:"created_at"`
	Batch            *Place     `json:"batch"`
	Excerpt          string     `json:"excerpt"`     // the body's first line that is not blank, cut to excerptRunes
	ImageCount       int        `json:"image_count"` // of the task's images
	DependsOn        []int64    `json:"depends_on"`  // the tasks it depends on, in id order
	Issue            *IssueView `json:"issue"`       // the issue it was imported from, nil for none
}

// excerptRunes is the most a row's excerpt holds.
const excerptRunes = 160

// View reads the task as a person sees it now. waiting is the scheduler's
// reason a task does not act, "" for none; nil off a server.
func (l *Loop) View(ctx context.Context, taskID int64, waiting func(int64) string) (View, error) {
	s, events, err := l.snapshot(ctx, taskID, nil)
	if err != nil {
		return View{}, err
	}

	t, f := s.Task, s.Facts

	p, err := l.Store.Project(ctx, t.ProjectID)
	if err != nil {
		return View{}, fmt.Errorf("task %d: project %d: %w", taskID, t.ProjectID, err)
	}

	usage, err := l.Store.UsageTotals(ctx, taskID)
	if err != nil {
		return View{}, fmt.Errorf("task %d: %w", taskID, err)
	}

	images, err := l.Store.TaskImages(ctx, taskID)
	if err != nil {
		return View{}, fmt.Errorf("task %d: %w", taskID, err)
	}

	turns, d := TurnsAndDuration(events)
	v := View{
		ID: t.ID, Project: p.Name, Title: t.Title, Body: t.Body, Images: make([]Image, len(images)), Requester: t.Requester,
		CreatedAt: t.CreatedAt.UTC(), Status: StatusOf(f), Batch: placeOf(s.Batch), Dependencies: s.Deps, Questions: []Question{},
		Agent: agentOf(s), Turns: turns, DurationMS: d.Milliseconds(),
		Usage: make([]UsageRow, len(usage)), Budget: budgetOf(s), Issue: issueOf(f),
	}
	v.Needs, v.NeedsYouSince = needsOf(s)
	v.NeedsYou = v.Needs != ""
	v.Waiting, v.WaitingUntil = waitingOf(s, waiting)

	if len(events) > 0 {
		v.LastEventID = events[len(events)-1].ID
	}

	if restoreRefusal(t, p, f) == "" {
		v.Restore = "available"
		if f.RestorePending {
			v.Restore = "pending"
		}
	}

	if st := f.OpenStop; st != nil {
		v.Stop = &Stop{Reason: st.Reason, Explanation: st.Explanation, Action: st.Action}

		if !st.ResetsAt.IsZero() {
			v.Stop.ResetsAt = new(st.ResetsAt.UTC())
		}

		if !st.NextCheck.IsZero() {
			v.Stop.NextCheck = new(st.NextCheck.UTC())
		}

		// The stop's explanation holds only the first question.
		if st.Reason == StopQuestion && f.Session != nil {
			suggested := f.Session.SuggestedAnswers

			for i, q := range f.Session.Questions {
				var answer string
				if i < len(suggested) {
					answer = suggested[i]
				}

				v.Questions = append(v.Questions, Question{q, answer})
			}
		}
	}

	if r := f.Review; r.Head != "" {
		v.Review = &Review{
			Rounds: f.ReviewFixes, Failed: r.Failed, Open: append([]Finding{}, r.Open...), Minor: append([]Finding{}, r.Minor...),
		}
	}

	if pr := shownPullRequest(s); pr != nil {
		pr.Failed = append([]string{}, pr.Failed...)
		v.PullRequest = pr
	}

	if x := ChangeOf(f); x != nil {
		v.Change = &Change{
			HeadCommit: x.HeadCommit, FilesChanged: x.FilesChanged, DiffStat: append([]string{}, x.DiffStat...),
			Flagged: Flagged{
				Workflows: append([]string{}, x.Flagged.Workflows...), Instructions: append([]string{}, x.Flagged.Instructions...),
				Large: append([]string{}, x.Flagged.Large...),
			},
			DiffPath: x.DiffPath, BundlePath: x.BundlePath,
		}
	}

	for i, img := range images {
		v.Images[i] = Image{img.ID, img.Name, img.Type, img.Size}
	}

	for i, u := range usage {
		v.Usage[i] = UsageRow{u.Source, u.Model, u.Input, u.Output, u.CacheRead, u.CacheWrite, u.CostEstimateUSD}
	}

	v.addCost(usage, f.CostMissing)

	return v, nil
}

// ListQuery narrows a list of tasks: to the project ProjectID when it is not
// 0, to the statuses in Statuses when it has any, and with NeedsYou to the
// tasks that need a person. Newest lists the newest first, and Limit, when it
// is not 0, keeps the first Limit tasks the other fields keep.
type ListQuery struct {
	ProjectID int64
	Statuses  []Status
	NeedsYou  bool
	NoBatch   bool // leaves out the tasks of batches
	Newest    bool
	Limit     int
}

// List lists the tasks q keeps, but a replay's shadows, oldest first unless q
// says newest. A removed project's tasks keep its name.
func (l *Loop) List(ctx context.Context, q ListQuery, waiting func(int64) string) ([]Row, error) {
	names, err := l.Store.ProjectNames(ctx)
	if err != nil {
		return nil, err
	}

	members := map[int64]bool{}

	if q.NoBatch {
		bs, err := l.Store.Batches(ctx, store.BatchFilter{})
		if err != nil {
			return nil, err
		}

		for _, b := range bs {
			for _, id := range b.Tasks {
				members[id] = true
			}
		}
	}

	ts, err := l.Store.Tasks(ctx, false)
	if err != nil {
		return nil, err
	}

	if q.Newest {
		slices.Reverse(ts)
	}

	latest, err := l.Store.LastEventIDs(ctx)
	if err != nil {
		return nil, err
	}

	rows, reads := []Row{}, batchReads{}

	for _, t := range ts {
		if q.Limit > 0 && len(rows) == q.Limit {
			break
		}

		if q.ProjectID != 0 && t.ProjectID != q.ProjectID || members[t.ID] {
			continue
		}

		r, err := l.row(ctx, t.ID, names[t.ProjectID], latest[t.ID], waiting, reads)
		if err != nil {
			return nil, err
		}

		if len(q.Statuses) > 0 && !slices.Contains(q.Statuses, r.Status) || q.NeedsYou && !r.NeedsYou {
			continue
		}

		rows = append(rows, r)
	}

	return rows, nil
}

type finishedRow struct {
	Row
	lastEventID int64
}

// A cancelled row can be restored by another process. Its newest event
// identifies the cached state. A task of a batch that has not ended is read
// anew each time: its batch changes with no event of its own.
func (l *Loop) row(ctx context.Context, taskID int64, project string, latest int64, waiting func(int64) string, reads batchReads) (Row, error) {
	if kept, ok := l.finished.Load(taskID); ok {
		r := kept.(*finishedRow)
		if r.Status == StatusDone || latest == r.lastEventID {
			return r.Row, nil
		}

		l.finished.CompareAndDelete(taskID, kept)
	}

	s, _, err := l.snapshot(ctx, taskID, reads)
	if err != nil {
		return Row{}, err
	}

	r, err := l.rowOf(ctx, s, project, waiting)
	if err != nil {
		return Row{}, err
	}

	if (s.Batch == nil || s.Batch.EndedAt != nil) && (r.Status == StatusDone || r.Status == StatusCancelled) && r.Waiting == "" &&
		Decide(s).Kind == KindNone {
		l.finished.Store(taskID, &finishedRow{Row: r, lastEventID: s.LastEventID})
	}

	return r, nil
}

// rowOf is the snapshot's task as a list shows it.
func (l *Loop) rowOf(ctx context.Context, s Snapshot, project string, waiting func(int64) string) (Row, error) {
	images, err := l.Store.TaskImages(ctx, s.Task.ID)
	if err != nil {
		return Row{}, fmt.Errorf("task %d: %w", s.Task.ID, err)
	}

	r := Row{
		ID: s.Task.ID, Project: project, Title: s.Task.Title, Status: StatusOf(s.Facts), CreatedAt: s.Task.CreatedAt.UTC(),
		Batch: placeOf(s.Batch), Excerpt: excerptOf(s.Task.Body), ImageCount: len(images), DependsOn: make([]int64, 0, len(s.Deps)),
		Issue: issueOf(s.Facts),
	}

	for _, d := range s.Deps {
		r.DependsOn = append(r.DependsOn, d.TaskID)
	}

	r.Needs, r.NeedsYouSince = needsOf(s)
	r.NeedsYou = r.Needs != ""
	r.Waiting, r.WaitingUntil = waitingOf(s, waiting)

	if st := s.Facts.OpenStop; st != nil {
		r.StopReason = st.Reason
	}

	if pr := shownPullRequest(s); pr != nil {
		r.PullRequestReady = pr.Ready
	}

	return r, nil
}

// excerptOf is the body's first line that is not blank, trimmed and cut to excerptRunes.
func excerptOf(body string) string {
	for line := range strings.Lines(body) {
		if line = strings.TrimSpace(line); line != "" {
			if r := []rune(line); len(r) > excerptRunes {
				line = string(r[:excerptRunes])
			}

			return line
		}
	}

	return ""
}

func placeOf(b *BatchFact) *Place {
	if b == nil {
		return nil
	}

	return &Place{ID: b.ID, Name: b.Name, Position: b.Position, Size: len(b.Tasks)}
}

// shownPullRequest is the task's pull request as its views show it: for a
// task of a batch the batch's, with only the head the task's own.
func shownPullRequest(s Snapshot) *PullRequest {
	if s.Batch == nil {
		return PullRequestOf(s.Facts, s.Watch.NoCI)
	}

	pr := batchPullRequest(s.Batch, s.Watch.NoCI)
	if pr != nil {
		pr.Head = ""
		if s.Facts.PR != nil {
			pr.Head = s.Facts.PR.Head
		}
	}

	return pr
}

// batchPullRequest is the batch's pull request as a person sees it, nil before
// its first publish: the watcher's, or before any task is verified the first
// that published, ready only once the batch is complete, merged once it is done.
func batchPullRequest(b *BatchFact, noCI bool) *PullRequest {
	i := b.State.Watcher
	if i < 0 {
		i = slices.IndexFunc(b.Facts, func(f Facts) bool { return f.PR != nil })
	}

	if i < 0 || b.Facts[i].PR == nil {
		return nil
	}

	pr := PullRequestOf(b.Facts[i], noCI)
	pr.Ready, pr.Failed = pr.Ready && b.State.Complete, append([]string{}, pr.Failed...)

	if b.State.Status == StatusDone {
		pr.State, pr.Ready = PRMerged, false
	}

	return pr
}

// needsOf is Needs with its time as a view carries it: UTC, nil for no need.
func needsOf(s Snapshot) (string, *time.Time) {
	way, since := Needs(s)
	if way == "" {
		return "", nil
	}

	return way, new(since.UTC())
}

// waitingOf is why the task does not act and until when: for a draft of a
// started batch the task whose turn it is, else the wait or the watch Decide
// gives, with its end when a clock has one. The scheduler tells those in
// Decide's words, and its own reasons, such as every slot taken or a failed
// look at a pull request, which come first with no end.
func waitingOf(s Snapshot, waiting func(int64) string) (string, *time.Time) {
	var (
		why   string
		until *time.Time
	)

	if why, until, ok := screenWait(s); ok {
		return why, until
	}

	if b := s.Batch; b != nil && b.StartedAt != nil && b.EndedAt == nil && !s.Facts.Started && b.State.Current >= 0 && b.State.Current < b.Position-1 {
		return fmt.Sprintf("Waits for task %d.", b.State.Current+1), nil
	}

	if a := Decide(s); a.Kind == KindWait || a.Kind == KindWatch {
		why = a.Why

		if !a.Until.IsZero() {
			until = new(a.Until.UTC())
		}
	}

	if waiting != nil {
		if told := waiting(s.Task.ID); told != "" && told != why {
			return told, nil
		}
	}

	return why, until
}

// budgetOf is what the snapshot's task used of its budget.
func budgetOf(s Snapshot) Budget {
	b := Budget{
		Turns: s.Facts.Turns, MaxTurns: s.Limits.Turns,
		// Rounded to even, as cavu task show rounds them.
		Minutes: int(math.RoundToEven(s.Facts.SessionTime.Minutes())), MaxMinutes: int(s.Limits.SessionTime / time.Minute),
	}

	if c := s.Limits.TaskMicroUSD; c > 0 {
		b.USD, b.MaxUSD = usd(s.Spent.TaskMicroUSD), usd(c)
	}

	if c := s.Limits.DayMicroUSD; c > 0 {
		b.DayUSD, b.MaxDayUSD = usd(s.Spent.DayMicroUSD), usd(c)
	}

	return b
}

func usd(microUSD int64) *float64 { return new(float64(microUSD) / 1e6) }

// BatchMark is a task's mark in its batch's views: MarkVerified for a
// verified task that is neither done nor cancelled, MarkWaiting for a draft of
// a started batch, else the task's status.
type BatchMark string

// The marks that are no status.
const (
	MarkVerified BatchMark = "verified"
	MarkWaiting  BatchMark = "waiting"
)

// BatchRow is a batch in a list. Its need is the one of the task the batch
// waits on: the current task, or the watcher once the batch is complete.
type BatchRow struct {
	ID               int64       `json:"id"`
	Project          string      `json:"project"`
	Name             string      `json:"name"`
	Status           Status      `json:"status"`
	Version          int64       `json:"version"`
	Size             int         `json:"size"`
	Verified         int         `json:"verified"`
	Marks            []BatchMark `json:"marks"`
	NeedsYou         bool        `json:"needs_you"`
	Needs            string      `json:"needs"`
	NeedsYouSince    *time.Time  `json:"needs_you_since"`
	NeedsTask        *int64      `json:"needs_task"`     // the task the need is on
	NeedsPosition    *int        `json:"needs_position"` // that task's place, from 1
	StopReason       string      `json:"stop_reason"`    // of that task's open stop
	TaskIDs          []int64     `json:"task_ids"`       // in order
	Waiting          string      `json:"waiting"`
	PullRequestReady bool        `json:"pull_request_ready"`
	CreatedAt        time.Time   `json:"created_at"`
	StartedAt        *time.Time  `json:"started_at"`
}

// BatchView is what a person reads about a batch.
type BatchView struct {
	BatchRow

	Tasks       []BatchTask  `json:"tasks"`
	Complete    bool         `json:"complete"`
	PullRequest *PullRequest `json:"pull_request"`
	Branch      string       `json:"branch"`
	Can         BatchCan     `json:"can"`
	DurationMS  int64        `json:"duration_ms"`
	Estimate
}

// BatchTask is a task of a batch in the batch's view.
type BatchTask struct {
	Row

	Agent      *AgentView `json:"agent,omitempty"`
	Turns      int        `json:"turns"`
	Tokens     int64      `json:"tokens"`
	Mark       BatchMark  `json:"mark"`
	DurationMS int64      `json:"duration_ms"`
}

// BatchCan is what a person can do with a batch now.
type BatchCan struct {
	Edit   bool `json:"edit"`
	Rename bool `json:"rename"`
	Start  bool `json:"start"`
	Skip   bool `json:"skip"`
	Finish bool `json:"finish"`
	Cancel bool `json:"cancel"`
	Delete bool `json:"delete"`
}

// BatchQuery narrows a list of batches as ListQuery narrows one of tasks.
type BatchQuery struct {
	ProjectID int64
	Statuses  []Status
	Newest    bool
	Limit     int
}

// BatchView reads the batch as a person sees it now, its tasks as a list
// shows them. Its time runs from its start to its tasks' newest event, as a
// task's runs from its start. waiting is as View takes it.
func (l *Loop) BatchView(ctx context.Context, id int64, waiting func(int64) string) (BatchView, error) {
	b, err := l.Store.Batch(ctx, id)
	if err != nil {
		return BatchView{}, err
	}

	p, err := l.Store.Project(ctx, b.ProjectID)
	if err != nil {
		return BatchView{}, fmt.Errorf("batch %d: project %d: %w", id, b.ProjectID, err)
	}

	sw, err := resolveSwitches(p, nil)
	if err != nil {
		return BatchView{}, fmt.Errorf("batch %d: %w", id, err)
	}

	reads := batchReads{}

	row, read, pr, err := l.batchRow(ctx, b, p.Name, waiting, reads)
	if err != nil {
		return BatchView{}, err
	}

	v := BatchView{
		BatchRow: row, Tasks: make([]BatchTask, len(b.Tasks)), Complete: read.State.Complete, PullRequest: pr,
		Branch: BranchName(b.Name), Can: canOf(read, row, sw.Publish),
	}

	if pr != nil {
		v.Branch = pr.Branch
	}

	var newest time.Time

	for i, task := range b.Tasks {
		s, events, err := l.snapshot(ctx, task, reads)
		if err != nil {
			return BatchView{}, err
		}

		r, err := l.rowOf(ctx, s, p.Name, waiting)
		if err != nil {
			return BatchView{}, err
		}

		usage, err := l.Store.UsageTotals(ctx, task)
		if err != nil {
			return BatchView{}, fmt.Errorf("task %d: %w", task, err)
		}

		turns, d := TurnsAndDuration(events)

		v.Tasks[i] = BatchTask{Row: r, Mark: row.Marks[i], Agent: agentOf(s), Turns: turns, DurationMS: d.Milliseconds()}
		for _, u := range usage {
			v.Tasks[i].Tokens += u.Input + u.Output + u.CacheRead + u.CacheWrite
		}

		v.addCost(usage, s.Facts.CostMissing)

		if len(events) > 0 && events[len(events)-1].At.After(newest) {
			newest = events[len(events)-1].At
		}
	}

	if b.StartedAt != nil && newest.After(*b.StartedAt) {
		v.DurationMS = newest.Sub(*b.StartedAt).Milliseconds()
	}

	return v, nil
}

// Batches lists the batches q keeps, oldest first unless q says newest.
func (l *Loop) Batches(ctx context.Context, q BatchQuery, waiting func(int64) string) ([]BatchRow, error) {
	names, err := l.Store.ProjectNames(ctx)
	if err != nil {
		return nil, err
	}

	f := store.BatchFilter{ProjectID: q.ProjectID}

	// A batch that ended is done or cancelled, so a list of neither reads none.
	if len(q.Statuses) > 0 && !slices.Contains(q.Statuses, StatusDone) && !slices.Contains(q.Statuses, StatusCancelled) {
		f.Ended = new(false)
	}

	bs, err := l.Store.Batches(ctx, f)
	if err != nil {
		return nil, err
	}

	if q.Newest {
		slices.Reverse(bs)
	}

	rows := []BatchRow{}

	for _, b := range bs {
		if q.Limit > 0 && len(rows) == q.Limit {
			break
		}

		r, _, _, err := l.batchRow(ctx, b, names[b.ProjectID], waiting, batchReads{})
		if err != nil {
			return nil, err
		}

		if len(q.Statuses) == 0 || slices.Contains(q.Statuses, r.Status) {
			rows = append(rows, r)
		}
	}

	return rows, nil
}

// batchRow is the batch as a list shows it, with its tasks' facts, kept in
// reads, and its pull request. Its need, its wait and its stop are those of
// the task it waits on: the current task, or the watcher once it is complete.
func (l *Loop) batchRow(ctx context.Context, b store.Batch, project string, waiting func(int64) string, reads batchReads) (BatchRow, *BatchFact, *PullRequest, error) {
	read, err := l.batchFacts(ctx, b)
	if err != nil {
		return BatchRow{}, nil, nil, err
	}

	reads[b.ID] = read
	st := read.State

	r := BatchRow{
		ID: b.ID, Project: project, Name: b.Name, Status: st.Status, Version: b.Version, Size: len(b.Tasks),
		Marks: make([]BatchMark, len(b.Tasks)), TaskIDs: append([]int64{}, b.Tasks...), CreatedAt: b.CreatedAt.UTC(),
	}

	if b.StartedAt != nil {
		r.StartedAt = new(b.StartedAt.UTC())
	}

	for i := range b.Tasks {
		r.Marks[i] = markOf(read, i)
		if st.Verified[i] {
			r.Verified++
		}
	}

	at := st.Current
	if at < 0 {
		at = st.Watcher
	}

	if at < 0 {
		return r, read, nil, nil
	}

	s, _, err := l.snapshot(ctx, b.Tasks[at], reads)
	if err != nil {
		return BatchRow{}, nil, nil, err
	}

	r.Waiting, _ = waitingOf(s, waiting)

	if r.Needs, r.NeedsYouSince = needsOf(s); r.Needs != "" {
		r.NeedsYou, r.NeedsTask, r.NeedsPosition = true, new(b.Tasks[at]), new(at+1)

		if stop := s.Facts.OpenStop; stop != nil {
			r.StopReason = stop.Reason
		}
	}

	var pr *PullRequest

	if s.Batch != nil {
		pr = batchPullRequest(s.Batch, s.Watch.NoCI)
		r.PullRequestReady = pr != nil && pr.Ready
	}

	return r, read, pr, nil
}

// markOf is the mark of the batch's task at i.
func markOf(b *BatchFact, i int) BatchMark {
	f := b.Facts[i]

	switch s := StatusOf(f); {
	case s == StatusDone || s == StatusCancelled:
		return BatchMark(s)
	case f.Verified:
		return MarkVerified
	case s == StatusDraft && b.StartedAt != nil:
		return MarkWaiting
	default:
		return BatchMark(s)
	}
}

// canOf is what a person can do with the batch: change its list until it is
// complete; rename or delete it until it starts, and start it on a project
// that publishes; and skip, finish or cancel it by the rules the engine's
// actions refuse by.
func canOf(b *BatchFact, r BatchRow, publish bool) BatchCan {
	started := b.StartedAt != nil

	return BatchCan{
		Edit:   b.EndedAt == nil && !b.State.Complete,
		Rename: !started,
		Start:  !started && len(b.Tasks) > 0 && publish,
		Skip:   cannotSkip(b, r.NeedsYou) == "",
		Finish: cannotFinish(b) == "",
		Cancel: cannotCancel(b) == "",
		Delete: !started,
	}
}
