package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mhersson/cavu/internal/store"
)

// The states of an imported issue's screen. Only a passed or an approved one
// lets its task start.
const (
	ImportScreening = "screening" // no verdict yet
	ImportPassed    = "passed"
	ImportFlagged   = "flagged" // waits for a person to approve or dismiss it
	ImportApproved  = "approved"
	ImportDismissed = "dismissed"
)

// The ways an imported issue needs a person.
const (
	NeedsFlagged = "flagged" // the screen flagged it: approve or dismiss it
	NeedsScreen  = "screen"  // the screen waits for a person's retry
)

// MaxScreenFailures is how many screens in a row may end with no verdict
// before the next waits for a person's retry.
const MaxScreenFailures = 3

const (
	// screenTimeout bounds one screen's session.
	screenTimeout = 10 * time.Minute
	// ImportRequester is the requester of a task imported from an issue.
	ImportRequester = "github"
	// maxTrigger bounds a flag's trigger as the record keeps it.
	maxTrigger = 500
	// screenCut is the detail of a screen that ended with no record of its end.
	screenCut = "The screen was cut off before it gave a verdict."
	// screenOff is the trigger of every issue of a project whose switch screen is off.
	screenOff = "The project's switch screen is off, so a person reviews every imported issue."
)

// screenBackoff is the wait after the nth screen in a row that gave no verdict.
func screenBackoff(n int) time.Duration { return time.Minute << max(n-1, 0) }

// ImportFact is the issue a task was imported from and where its screen stands.
type ImportFact struct {
	Number      int
	URL         string
	State       string    // one of the Import states
	Trigger     string    // a flag's: what in the issue set it off
	FlaggedAt   time.Time // when the screen flagged it
	screenTurns int
	usageChecks int
	selection   *Selection // the last screen's, independent of the task's first run
	stop        *StopFact
	Screening   bool      // a screen started and its end is not recorded
	Failures    int       // screens in a row that gave no verdict, since the import or a person's retry
	Failure     string    // why the newest of them gave none
	FailedAt    time.Time // when it ended
	ScreenedAt  time.Time // when the newest screen ended, whatever its verdict
	ScreenCount int       // screens that ended
	Spent       bool      // the newest screen found the task's money cap spent, which only a person's retry gives again
}

// Held reports whether the issue keeps its task from starting: it has
// neither passed its screen nor been approved by a person.
func (im *ImportFact) Held() bool {
	return im.State != ImportPassed && im.State != ImportApproved
}

// waitsForPerson also covers a refusal that retrying unchanged cannot fix.
func (im *ImportFact) waitsForPerson() bool {
	return im.State == ImportScreening && !im.Screening &&
		(im.Failures >= MaxScreenFailures || im.Spent || im.stop != nil && im.stop.Action == ClearRetry)
}

// due is when the next screen of a held issue may start, the zero time for
// at once, and false while it waits for a person.
func (im *ImportFact) due() (time.Time, bool) {
	switch {
	case im.State != ImportScreening:
		return time.Time{}, false
	case im.Screening || im.Failures == 0:
		return time.Time{}, true
	case im.waitsForPerson():
		return time.Time{}, false
	case im.stop != nil:
		return im.stop.retryAt(), true
	}

	return im.FailedAt.Add(screenBackoff(im.Failures)), true
}

func (f *Facts) screenDueAt() (time.Time, bool) {
	at, due := f.Import.due()
	if due && !f.Import.Screening && at.Before(f.retryAfterPause) {
		at = f.retryAfterPause
	}

	return at, due
}

// ScreenDue reports whether a screen of the task's issue may start at now: a
// draft whose issue has no verdict and does not wait for a person, past the
// wait after a screen that gave none. A screen whose end is not recorded is
// due at once: its end is recorded first.
func ScreenDue(f Facts, now time.Time) bool {
	if f.Import == nil || f.Started || f.Cancelled {
		return false
	}

	at, ok := f.screenDueAt()

	return ok && !now.Before(at)
}

// ScreenSettled reports whether the task's issue will never be screened
// again: it has a verdict, or the task left its draft by a way other than a
// cancel, which a restore undoes.
func ScreenSettled(f Facts) bool {
	return f.Import == nil || f.Import.State != ImportScreening || f.Started
}

// imported folds an event of an imported issue into the facts.
func (f *Facts) imported(e store.Event) {
	if e.Type == IssueImported {
		p := decode[IssueImportedPayload](e.Payload)
		f.Import = &ImportFact{Number: p.Number, URL: p.URL, State: ImportScreening}

		return
	}

	im := f.Import
	if im == nil {
		return
	}

	switch e.Type {
	case TurnReserved:
		if im.Screening && e.RunID == 0 {
			im.screenTurns++
		}
	case ScreenStarted:
		im.screenTurns = 0
		im.selection, im.stop = decode[ScreenStartedPayload](e.Payload).Selection, nil
		im.Screening = im.State == ImportScreening
	case ScreenEnded:
		if im.State != ImportScreening {
			return
		}

		p := decode[ScreenEndedPayload](e.Payload)
		im.Screening, im.ScreenedAt = false, e.At
		im.ScreenCount++

		if p.CostMissing {
			f.CostMissing++
		}

		f.recordPause(e.At, p.Failure == OutcomePaused)

		if p.Failure == OutcomePaused && f.pauseAborts < maxPauseAborts {
			return
		}

		switch p.Outcome {
		case ScreenPass:
			im.State, im.usageChecks = ImportPassed, 0
		case ScreenFlag:
			im.usageChecks = 0
			im.State, im.Trigger, im.FlaggedAt = ImportFlagged, p.Trigger, e.At
		default:
			im.Failures++
			im.Failure, im.FailedAt, im.Spent = p.Detail, e.At, p.Spent

			switch p.Failure {
			case OutcomePaused:
				im.stop = &StopFact{Reason: StopAgentError, Action: ClearRetry}
				im.Failure = repeatedPauses
			case OutcomeUsageLimit:
				a := usageStop(e.At, p.ResetsAt, im.usageChecks, p.Detail)
				if !a.NextCheck.IsZero() {
					im.usageChecks++
				}

				im.stop = &StopFact{Reason: a.Stop, Action: a.Clear, ResetsAt: a.ResetsAt, NextCheck: a.NextCheck}

				im.Failure = a.Explain
				if im.waitsForPerson() {
					// The connection may become available before this draft can run.
					im.Failure = withDetail("Check the account's allowance and retry the screen when usage is available", p.Detail)
				}
			case OutcomeRestricted:
				im.stop = &StopFact{Reason: StopEndpoint, Action: ClearRetry}
				im.Failure = withDetail(restricted, p.Detail)
			case OutcomeUnsupported:
				im.stop = &StopFact{Reason: StopAgentError, Action: ClearRetry}
				im.Failure = withDetail("Check the review model and supported features, then retry the screen", p.Detail)
			}
		}
	case ScreenRetried:
		// A person's action: the task's spend counts from here, as after a retry of a stop.
		im.Failures, im.Spent, im.stop, f.LastHumanEventID = 0, false, nil, e.ID
		im.usageChecks, f.pauseAborts, f.retryAfterPause = 0, 0, time.Time{}
	case IssueApproved:
		if im.State == ImportFlagged {
			im.State = ImportApproved
		}
	case IssueDismissed:
		if im.State == ImportFlagged {
			im.State = ImportDismissed
		}
	}
}

// heldRefusal refuses the start of a task whose issue is held.
func heldRefusal(im *ImportFact) error { return refuse("%s", heldText(im)) }

// heldText says why a task whose issue is held may not start.
func heldText(im *ImportFact) string {
	if im.State == ImportFlagged {
		return "the screen flagged the task's issue (" + im.Trigger + "); a person approves or dismisses it"
	}

	return "the task's issue has not passed its screen yet"
}

// ImportIssues takes in, as a draft held for its screen, each open issue of the
// project's repository that was created after the project's import was turned
// on and that no import holds yet. It starts nothing, queues nothing and joins
// no batch. It returns how many issues it took in; one it found taken in
// already, by this call or another at the same time, counts as none. The
// project records the error a look met, which a look that answers clears.
func (l *Loop) ImportIssues(ctx context.Context, projectID int64) (int, error) {
	p, err := l.Store.Project(ctx, projectID)
	if err != nil {
		return 0, fmt.Errorf("project %d: %w", projectID, err)
	}

	if p.RemovedAt != nil || p.Issues.Since == nil {
		return 0, nil
	}

	pass, err := l.newPass(ctx, 0)
	if err != nil {
		return 0, err
	}

	n, err := l.importNew(ctx, pass, p)

	switch {
	case ctx.Err() != nil:
		return n, err // a look the server's stop cut short says nothing of the project
	case errors.Is(err, store.ErrWindowMoved):
		return n, nil // the project changed under the look, which says nothing of the new window
	}

	moved, noted := l.noteImportFault(ctx, pass, p, err)
	if moved {
		return n, nil // the error belongs to a window the project no longer has
	}

	return n, errors.Join(err, noted)
}

// importNew is ImportIssues' look at the project's repository, from the page
// the window's last look left for it, which the project keeps over a restart.
// Every write holds only while the project has the window the look read.
func (l *Loop) importNew(ctx context.Context, pass *pass, p store.Project) (int, error) {
	since, w := *p.Issues.Since, store.WindowOf(p)

	page := max(p.ImportPage, 1)

	values, err := l.Store.Settings(ctx)
	if err != nil {
		return 0, err
	}

	access, err := l.forgeAccess(ctx, p, values)
	if err != nil {
		return 0, fmt.Errorf("project %d: %w", p.ID, err)
	}

	list, err := l.Runner.NewIssues(ctx, IssueQuery{RepoURL: p.RepoURL, Access: access, Since: since, Page: page})
	if err != nil {
		return 0, fmt.Errorf("project %d: issues: %w", p.ID, err)
	}

	n := 0

	for _, is := range list.Issues {
		// The forge's creation time decides, whatever the list held.
		if !is.CreatedAt.After(since) {
			continue
		}

		created, err := l.importIssue(ctx, pass, p, is, w)
		if err != nil {
			return n, fmt.Errorf("project %d: issue %d: %w", p.ID, is.Number, err)
		}

		if created {
			n++
		}
	}

	if next := max(list.Next, 1); next != p.ImportPage {
		if err := l.Store.SetImportPage(ctx, p.ID, next, w); err != nil {
			return n, fmt.Errorf("project %d: %w", p.ID, err)
		}
	}

	return n, nil
}

// noteImportFault records on the project how its newest look for new issues
// ended, as the project read before the look holds it: the error it met, from
// when it was first met, or none once a look answers. It writes only a change,
// and only while the project has the window the look read; moved reports that
// it has another.
func (l *Loop) noteImportFault(ctx context.Context, pass *pass, p store.Project, cause error) (moved bool, err error) {
	var fault string
	if cause != nil {
		fault = pass.mask(cause.Error())
	}

	if fault == p.ImportFault && cause == nil {
		return false, nil
	}

	// Written again when unchanged too, to learn whether the window still holds; the first time stays.
	at := l.Now()
	if fault == p.ImportFault && p.ImportFaultAt != nil {
		at = *p.ImportFaultAt
	}

	err = l.Store.SetImportFault(ctx, p.ID, fault, at, store.WindowOf(p))

	switch {
	case errors.Is(err, store.ErrWindowMoved):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("project %d: %w", p.ID, err)
	}

	return false, nil
}

// importIssue stores the issue as a new draft of the project unless an import
// of it exists, while the project has the window w, and reports whether it
// stored one.
func (l *Loop) importIssue(ctx context.Context, pass *pass, p store.Project, is Issue, w store.ImportWindow) (bool, error) {
	if is.Repo == "" || is.ID <= 0 || is.Number <= 0 || !strings.HasPrefix(is.URL, "https://") {
		return false, errors.New("the forge gave no repository, id, number or https address for it")
	}

	payload, err := pass.encode(IssueImportedPayload{Number: is.Number, URL: is.URL})
	if err != nil {
		return false, err
	}

	now := l.Now()
	t := store.Task{ProjectID: p.ID, Title: IssueTitle(is), Body: IssueBody(is), Requester: ImportRequester, CreatedAt: now}
	im := store.Import{ProjectID: p.ID, Repo: is.Repo, IssueID: is.ID, Number: is.Number, URL: is.URL, CreatedAt: is.CreatedAt}

	_, created, err := l.Store.ImportIssue(ctx, im, t, store.Event{At: now, Type: IssueImported, Actor: actorEngine, Payload: payload}, w)

	return created, err
}

// IssueTitle is the title of an issue's task: the issue's on one line, cut to
// the most a title holds, or its number when it has none.
func IssueTitle(is Issue) string {
	title := strings.Join(strings.FieldsFunc(is.Title, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if title == "" {
		return fmt.Sprintf("GitHub issue %d", is.Number)
	}

	if utf8.RuneCountInString(title) > maxTitle {
		title = string([]rune(title)[:maxTitle])
	}

	return title
}

// IssueBody is the body of an issue's task: the issue's description, then the
// link to the issue.
func IssueBody(is Issue) string {
	link := fmt.Sprintf("GitHub issue %d: %s", is.Number, is.URL)
	if body := strings.TrimSpace(is.Body); body != "" {
		return body + "\n\n" + link
	}

	return link
}

// Screen screens the imported issue of the task when its screen is due, and
// records how it ended: a pass releases the task as an ordinary draft, a flag
// holds it for a person, and a screen with no verdict leaves it held for the
// next. With images, those the screen read become the task's in the one write
// that records its verdict, and a screen with no verdict keeps none. A screen
// whose end a stop cut off is recorded first, as one with no verdict. It starts
// no task, and queues none.
func (l *Loop) Screen(ctx context.Context, taskID int64) error {
	s, err := l.Snapshot(ctx, taskID)
	if err != nil {
		return err
	}

	f, t := s.Facts, s.Task
	if !ScreenDue(f, l.Now()) {
		return nil
	}

	pass, stop, err := l.runningPass(ctx, taskID, s.Selection)
	if err != nil {
		return err
	}
	defer stop()

	if f.Import.Screening {
		cut := ScreenEndedPayload{
			Outcome: ScreenIncomplete, Detail: screenCut, Turns: f.Import.screenTurns,
			CostMissing: f.Import.screenTurns > 0 && f.Import.selection != nil && f.Import.selection.Harness == HarnessCodex,
		}

		return pass.write(ctx, s.LastEventID, 0, nil, draft{ScreenEnded, actorEngine, cut})
	}

	p, err := l.Store.Project(ctx, t.ProjectID)
	if err != nil {
		return fmt.Errorf("task %d: project %d: %w", taskID, t.ProjectID, err)
	}

	sw, err := resolveSwitches(p, nil)
	if err != nil {
		return err
	}

	if !sw.Screen {
		return pass.write(ctx, s.LastEventID, 0, nil,
			draft{ScreenStarted, actorEngine, ScreenStartedPayload{Why: "the project's switch screen is off"}},
			draft{ScreenEnded, actorEngine, ScreenEndedPayload{Outcome: ScreenFlag, Trigger: screenOff}})
	}

	// The task's cap counts every screen since a person last acted: a retry of its own gives none.
	if c := s.Limits.TaskMicroUSD; c > 0 && s.Spent.TaskMicroUSD >= c {
		return pass.write(ctx, s.LastEventID, 0, nil,
			draft{ScreenStarted, actorEngine, ScreenStartedPayload{Images: p.Issues.Images, Why: "the task's money cap is spent"}},
			draft{ScreenEnded, actorEngine, ScreenEndedPayload{Outcome: ScreenIncomplete, Spent: true, Detail: fmt.Sprintf(
				"The screens spent %s of the task's %s money cap since a person last acted; retrying the screen gives the whole cap again.",
				dollars(s.Spent.TaskMicroUSD), dollars(c))}})
	}

	if _, waits := sessionWait(s); waits {
		return nil // The scheduler reads the draft again later.
	}

	c, selection, err := l.screenConfig(ctx, p, s)
	if err != nil {
		// Recorded as a screen with no verdict, so its count and its cap hold, and a person reads why.
		return pass.write(ctx, s.LastEventID, 0, nil,
			draft{ScreenStarted, actorEngine, ScreenStartedPayload{Images: p.Issues.Images, Why: "the screen's config cannot be built"}},
			draft{ScreenEnded, actorEngine, ScreenEndedPayload{Outcome: ScreenIncomplete, Detail: "The screen cannot be configured: " + err.Error()}})
	}

	pass.maskCredential(c.Endpoint.Credential)

	why := "screening the issue's text"
	if c.Images {
		why = "screening the issue's text and images"
	}

	c.claimInference(taskID)

	if err := pass.write(ctx, s.LastEventID, 0, nil, draft{ScreenStarted, actorEngine, ScreenStartedPayload{Claim: c.Claim, Selection: selection, Images: c.Images, Why: why}}); err != nil {
		return err
	}

	res, err := l.Runner.Screen(ctx, *c)
	if countErr := l.reconcileTurns(ctx, c.Claim, &res.Turns); countErr != nil {
		return countErr
	}

	if !c.Images {
		res.Images = nil // the project asked for none
	}

	rctx, cancel := recording(ctx)
	defer cancel()

	switch {
	case ctx.Err() != nil:
		res.Outcome, res.Detail, res.Failure = ScreenIncomplete, screenCut, ""
	case err != nil:
		res.Outcome, res.Detail = ScreenIncomplete, err.Error()
	case res.Outcome != ScreenPass && res.Outcome != ScreenFlag:
		res.Outcome = ScreenIncomplete
		if res.Detail == "" {
			res.Detail = "The screen gave no verdict."
		}
	}

	var staged []*store.Upload

	if res.Outcome != ScreenIncomplete {
		if staged, err = l.stageScreened(rctx, t, f.Import.Number, res.Images); err != nil {
			res.Outcome, res.Detail = ScreenIncomplete, "The screened images could not be kept: "+err.Error()
		}
	}

	defer discard(staged)

	end := ScreenEndedPayload{
		Version: res.Version, CostMissing: c.Harness == HarnessCodex && (res.Turns > 0 || len(res.Usage) > 0),
		Outcome: res.Outcome, Detail: res.Detail, Images: len(staged), LeftOut: res.LeftOut, Turns: res.Turns, CostEstimateUSD: res.CostEstimateUSD,
	}

	if res.Outcome == ScreenIncomplete {
		end.Failure = res.Failure
		if res.Failure == OutcomeUsageLimit && res.ResetsAt.After(l.Now()) {
			end.ResetsAt = res.ResetsAt
		}
	}

	if res.Outcome == ScreenFlag {
		end.Trigger = clip(strings.TrimSpace(res.Trigger), maxTrigger)
		if end.Trigger == "" {
			end.Trigger = "The screen flagged the issue and named no part of it."
		}
	}

	// The images and the verdict are kept in one write, so no attempt's images
	// are the task's without its verdict. It is recorded whatever a person did
	// meanwhile: a cancelled task keeps its verdict for a restore.
	events, err := pass.events(taskID, 0, draft{ScreenEnded, actorRunner, end})
	if err != nil {
		return err
	}

	if _, err := l.Store.AppendKeeping(rctx, taskID, -1, staged, events, res.Usage); err != nil {
		if end.Outcome != ScreenIncomplete {
			end.Outcome, end.Trigger, end.Images = ScreenIncomplete, "", 0
			end.Detail = "The screen's images and verdict could not be kept: " + err.Error()
		}

		return errors.Join(err, pass.write(rctx, -1, 0, res.Usage, draft{ScreenEnded, actorRunner, end}))
	}

	return nil
}

// screenConfig builds the config of a screen of the snapshot's task's issue:
// the endpoint, the review role's model and effort, and while a money cap is
// in force the least of what the task's cap and the day's have left, the
// task's counted since a person last acted, earlier screens included.
func (l *Loop) screenConfig(ctx context.Context, p store.Project, s Snapshot) (*ScreenConfig, *Selection, error) {
	if s.selectionErr != nil {
		return nil, nil, s.selectionErr
	}

	t := s.Task

	values, err := l.Store.Settings(ctx)
	if err != nil {
		return nil, nil, err
	}

	// Keep the screen on the harness whose limits the snapshot read.
	values, selection, err := l.resolveSelection(ctx, values, nil, s.Selection)
	if err != nil {
		return nil, nil, err
	}

	if err := l.checkConnection(ctx, selection.Harness, selection.Connection); err != nil {
		return nil, nil, err
	}

	// Only what the screen uses: no commit identity, and none of the project's secrets.
	rc, err := runSettings(values, false)
	if err != nil {
		return nil, nil, err
	}

	if rc.Harness == HarnessClaudeCode {
		if rc.Endpoint.Credential, _, err = l.Vault.GetForMode(ctx, SecretEndpointCredential, rc.Endpoint.Mode); err != nil {
			return nil, nil, err
		}
	}

	// The forge is asked only for images.
	if p.Issues.Images {
		if rc.Repo.Access, err = l.forgeAccess(ctx, p, values); err != nil {
			return nil, nil, err
		}
	}

	im, err := l.Store.ImportOf(ctx, t.ID)
	if err != nil {
		return nil, nil, err
	}

	var c ScreenConfig

	c.InstanceID, c.Image = rc.InstanceID, l.Image
	c.Harness, c.Connection = selection.Harness, selection.Connection
	c.Repo.URL, c.Repo.Access = p.RepoURL, rc.Repo.Access
	c.Issue.Number, c.Issue.Title, c.Issue.Body = s.Facts.Import.Number, t.Title, t.Body
	c.Issue.Repo, c.Issue.ID = im.Repo, im.IssueID
	c.Images = p.Issues.Images
	c.Endpoint = rc.Endpoint
	c.Agent.Model, c.Agent.Effort, c.Agent.Timeout = rc.Agent.Review.Model, rc.Agent.Review.Effort, screenTimeout

	if s.Limits.capped() {
		c.Budget.Capped, c.Budget.MicroUSD, c.Budget.Prices = true, moneyLeft(s), s.prices
	}

	return &c, selection, nil
}

// stageScreened receives the images a screen read as uploads of the task's,
// each of a type a task's image may have, as its contents show, and within the
// size a task's image may have, until the task's images would be full. None is
// the task's until AppendKeeping keeps the uploads with the screen's verdict.
// On an error it discards what it received.
func (l *Loop) stageScreened(ctx context.Context, t store.Task, number int, images []TaskImage) ([]*store.Upload, error) {
	var staged []*store.Upload

	for i, img := range images {
		typ := http.DetectContentType(img.Data)
		if typ != img.Type || !slices.Contains(ImageTypes, typ) || int64(len(img.Data)) > ImageMaxBytes {
			continue
		}

		name := fmt.Sprintf("issue-%d-image-%d%s", number, i+1, imageExt(typ))

		u, err := l.Store.ReceiveImage(ctx, store.Image{TaskID: t.ID, Name: name, Type: typ}, bytes.NewReader(img.Data), TaskImagesMaxBytes)
		if errors.Is(err, store.ErrImagesFull) {
			break
		}

		if err != nil {
			discard(staged)

			return nil, err
		}

		staged = append(staged, u)
	}

	return staged, nil
}

func discard(uploads []*store.Upload) {
	for _, u := range uploads {
		u.Discard()
	}
}

// imageExt is the file extension of an image type.
func imageExt(typ string) string {
	return map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}[typ]
}

// Approve records that a person approved the issue the screen flagged, which
// releases its task as an ordinary draft. It starts nothing.
func (l *Loop) Approve(ctx context.Context, taskID int64) error {
	return l.human(ctx, taskID, IssueApproved, struct{}{}, flaggedOnly)
}

// Dismiss records that a person dismissed the issue the screen flagged, which
// closes its import and cancels its task for good: a later delivery of the
// issue finds the import, and no restore brings the task back.
func (l *Loop) Dismiss(ctx context.Context, taskID int64) error {
	return l.human(ctx, taskID, IssueDismissed, struct{}{}, flaggedOnly)
}

// flaggedOnly allows a person's decision on a flagged issue alone.
func flaggedOnly(f Facts, _ store.Project, _ *store.Batch) (bool, error) {
	switch {
	case f.Import == nil:
		return false, refuse("the task was not imported from an issue")
	case f.Cancelled:
		return false, refuse("the task is cancelled")
	case f.Import.State != ImportFlagged:
		return false, refuse("the task's issue is %s, not flagged", f.Import.State)
	}

	return true, nil
}

// retryScreen records a person's retry of the screen of an issue whose newest
// screens gave no verdict, which restarts their count. It starts no task.
func (l *Loop) retryScreen(ctx context.Context, taskID int64) error {
	return l.human(ctx, taskID, ScreenRetried, struct{}{}, func(f Facts, _ store.Project, _ *store.Batch) (bool, error) {
		if !screenRetriable(f) {
			return false, refuse("the task's issue has no failed screen to retry")
		}

		return true, nil
	})
}

// screenRetriable reports whether the task is a draft whose issue's newest
// screens gave no verdict and none runs.
func screenRetriable(f Facts) bool {
	im := f.Import

	return im != nil && !f.Started && !f.Cancelled && im.State == ImportScreening && !im.Screening && im.Failures > 0
}

// screenWait is why a draft whose issue has no verdict waits, and until when,
// with ok; a draft that waits for a person's retry waits for nothing else.
func screenWait(s Snapshot) (why string, until *time.Time, ok bool) {
	f := s.Facts

	im := f.Import
	if im == nil || f.Started || f.Cancelled || im.State != ImportScreening {
		return "", nil, false
	}

	at, due := f.screenDueAt()

	switch {
	case im.Screening:
		return "The screen is reading the issue.", nil, true
	case !due:
		return "", nil, true
	}

	if wait, waits := sessionWait(s); waits {
		if !wait.Until.IsZero() {
			until = new(wait.Until.UTC())
		}

		return "The issue's screen waits: " + wait.Why, until, true
	}

	if im.Failures > 0 {
		return "The last screen gave no verdict, so another runs: " + im.Failure, new(at.UTC()), true
	}

	return "The issue waits for its screen.", nil, true
}

// SetIssueImport turns the project's import of new issues on or off at now.
// Turning it on when it is off starts a new window: only issues created after
// now come in. Turning it on when it is on keeps the window it has.
func SetIssueImport(p *store.Project, on bool, now time.Time) {
	switch {
	case !on:
		p.Issues.Since = nil
	case p.Issues.Since == nil:
		p.Issues.Since = new(time.UnixMilli(now.UnixMilli()))
	}
}
