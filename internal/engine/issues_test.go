package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
)

// issueAt is an open issue of the harness's repository created at created.
func issueAt(id int64, number int, created time.Time) engine.Issue {
	return engine.Issue{
		Repo: "github.com/4242", ID: id, Number: number, URL: "https://github.com/o/web/issues/" + strings.Repeat("1", number),
		Title: "Save crashes", Body: "Pressing save crashes the app.", CreatedAt: created,
	}
}

// importOn turns the harness project's import of issues on at the clock's
// now, with or without images, and returns the project.
func (h *harness) importOn(images bool) store.Project {
	h.t.Helper()

	p, err := h.store.Project(h.t.Context(), h.task.ProjectID)
	require.NoError(h.t, err)

	engine.SetIssueImport(&p, true, h.clock.Now())
	p.Issues.Images = images
	require.NoError(h.t, engine.EditProject(h.t.Context(), h.store, p))

	// A passed baseline, which EditProject keeps, so a released draft may start.
	p.Baseline = &store.Baseline{Commit: "base123", Passed: true, At: h.clock.Now()}
	require.NoError(h.t, h.store.UpdateProject(h.t.Context(), p))

	return p
}

// deliver has the forge list issues at the next look and takes them in.
func (h *harness) deliver(issues ...engine.Issue) int {
	h.t.Helper()

	h.runner.mu.Lock()
	h.runner.issues = append(h.runner.issues, step[engine.IssueList]{res: engine.IssueList{Issues: issues}})
	h.runner.mu.Unlock()

	n, err := h.loop.ImportIssues(h.t.Context(), h.task.ProjectID)
	require.NoError(h.t, err)

	return n
}

// imported returns the one task imported from the issue with id.
func (h *harness) imported(issueID int64) store.Task {
	h.t.Helper()

	ims, err := h.store.Imports(h.t.Context())
	require.NoError(h.t, err)

	var found []store.Import

	for _, im := range ims {
		if im.IssueID == issueID {
			found = append(found, im)
		}
	}

	require.Len(h.t, found, 1)

	task, err := h.store.Task(h.t.Context(), found[0].TaskID)
	require.NoError(h.t, err)

	return task
}

func (h *harness) screen(id int64, results ...engine.ScreenResult) {
	h.t.Helper()

	h.runner.mu.Lock()
	for _, r := range results {
		h.runner.screens = append(h.runner.screens, step[engine.ScreenResult]{res: r})
	}
	h.runner.mu.Unlock()

	require.NoError(h.t, h.loop.Screen(h.t.Context(), id))
}

// startable reports whether a person's start of the task is refused.
func (h *harness) refusedStart(id int64) error {
	h.t.Helper()

	err := h.loop.Start(h.t.Context(), id)
	if err != nil {
		require.ErrorIs(h.t, err, engine.ErrRefused)
	}

	return err
}

func flagged(trigger string) engine.ScreenResult {
	return engine.ScreenResult{Outcome: engine.ScreenFlag, Trigger: trigger}
}

func TestImportTakesInOnlyIssuesCreatedAfterItWasTurnedOn(t *testing.T) {
	h := newHarness(t)

	older := issueAt(1, 1, h.clock.Now().Add(-24*time.Hour))

	// Off, no look is made and nothing comes in.
	n, err := h.loop.ImportIssues(t.Context(), h.task.ProjectID)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, h.runner.callsOf("issues"))

	ims, err := h.store.Imports(t.Context())
	require.NoError(t, err)
	assert.Empty(t, ims)

	h.clock.Advance(time.Hour)
	p := h.importOn(false)

	// The older issue was edited and reopened since; a new one was filed.
	h.clock.Advance(time.Minute)

	newer := issueAt(2, 2, h.clock.Now())
	assert.Equal(t, 1, h.deliver(older, newer))

	q := h.runner.callsOf("issues")[0].query
	assert.True(t, q.Since.Equal(*p.Issues.Since), "the window starts when import was turned on")
	assert.Equal(t, "https://example.com/web.git", q.RepoURL)

	ims, err = h.store.Imports(t.Context())
	require.NoError(t, err)
	require.Len(t, ims, 1)
	assert.Equal(t, int64(2), ims[0].IssueID)
	assert.Equal(t, "github.com/4242", ims[0].Repo)

	task := h.imported(2)
	v := h.viewOf(task.ID, nil)
	assert.Equal(t, engine.StatusDraft, v.Status)
	require.NotNil(t, v.Issue)
	assert.Equal(t, engine.ImportScreening, v.Issue.Screen, "it enters screening")
	assert.Equal(t, newer.URL, v.Issue.URL)

	t.Run("turned off and on again, a new window starts", func(t *testing.T) {
		engine.SetIssueImport(&p, false, h.clock.Now())
		require.NoError(t, engine.EditProject(t.Context(), h.store, p))

		h.clock.Advance(time.Hour)
		p = h.importOn(false)

		between := issueAt(3, 3, h.clock.Now().Add(-time.Minute))
		assert.Zero(t, h.deliver(between))
		assert.True(t, h.runner.callsOf("issues")[1].query.Since.Equal(h.clock.Now()))
	})
}

func TestImportIsOncePerIssue(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)

	is := issueAt(7, 7, h.clock.Now())

	assert.Equal(t, 1, h.deliver(is))
	assert.Zero(t, h.deliver(is), "a second delivery finds the import")

	var wg sync.WaitGroup

	h.runner.mu.Lock()
	for range 6 {
		h.runner.issues = append(h.runner.issues, step[engine.IssueList]{res: engine.IssueList{Issues: []engine.Issue{is}}})
	}
	h.runner.mu.Unlock()

	var (
		ns   [6]int
		errs [6]error
	)

	for i := range 6 {
		wg.Go(func() { ns[i], errs[i] = h.loop.ImportIssues(t.Context(), h.task.ProjectID) })
	}

	wg.Wait()

	for i := range 6 {
		require.NoError(t, errs[i])
		assert.Zero(t, ns[i])
	}

	task := h.imported(7)
	assert.Equal(t, "Save crashes", task.Title)
	assert.Equal(t, "Pressing save crashes the app.\n\nGitHub issue 7: "+is.URL, task.Body)
	assert.Equal(t, engine.ImportRequester, task.Requester)

	tasks, err := h.store.Tasks(t.Context(), false)
	require.NoError(t, err)
	assert.Len(t, tasks, 2, "the harness's task and the one draft")
}

func TestAPassingScreenMakesAnOrdinaryDraft(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))

	task := h.imported(7)

	require.Error(t, h.refusedStart(task.ID), "an issue that was not screened does not start")

	h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass, Turns: 1, Usage: []store.Usage{{Source: "agent", Model: "model-a", Input: 5}}})

	c := h.runner.callsOf("screen")[0].screen
	assert.False(t, c.Images)
	assert.Equal(t, "Save crashes", c.Issue.Title)
	assert.Contains(t, c.Issue.Body, "Pressing save crashes the app.")
	assert.Equal(t, 7, c.Issue.Number)
	assert.Equal(t, "github.com/4242", c.Issue.Repo, "images come from the issue its import recorded")
	assert.Equal(t, int64(7), c.Issue.ID)
	assert.Equal(t, "model-a", c.Agent.Model, "the review role's model, which falls back on the work model")
	assert.Equal(t, "inst-1", c.InstanceID)

	v := h.viewOf(task.ID, nil)
	assert.Equal(t, engine.StatusDraft, v.Status)
	assert.Equal(t, engine.ImportPassed, v.Issue.Screen)
	assert.False(t, v.NeedsYou)
	assert.Len(t, v.Usage, 1, "the screen's usage is the task's")

	for _, e := range h.recorded(task.ID) {
		assert.NotEqual(t, engine.TaskStarted, e.Type, "a passing screen starts nothing")
	}

	require.NoError(t, h.refusedStart(task.ID))
	assert.Equal(t, engine.StatusQueued, h.statusOf(task.ID))
}

func TestScreenSelectionDoesNotBindTheTask(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))
	task := h.imported(7)

	h.loop.CodexConnection = func(context.Context) (string, error) { return "connection-1", nil }
	h.set("harness", engine.HarnessCodex)
	h.set("model_review", "model-b")
	h.set("effort_review", "low")
	h.set("task_budget_usd", "1")
	h.set("endpoint_url", "https://gateway.example")
	h.set("endpoint_auth_header", "bearer")
	require.NoError(t, h.store.PutSecret(ctx, engine.SecretEndpointCredential, []byte("invalid ciphertext")))

	h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass, Version: "1.2.3"})
	calls := h.runner.callsOf("screen")
	require.Len(t, calls, 1)
	c := calls[0].screen
	assert.Equal(t, engine.HarnessCodex, c.Harness)
	assert.Equal(t, "connection-1", c.Connection)
	assert.Equal(t, "subscription", c.Endpoint.Mode)
	assert.Empty(t, c.Endpoint.URL)
	assert.Empty(t, c.Endpoint.AuthHeader)
	assert.Empty(t, c.Endpoint.Credential)
	assert.False(t, c.Budget.Capped)
	assert.Equal(t, "model-b", c.Agent.Model)
	assert.Equal(t, "low", c.Agent.Effort)

	starts := h.recordedOf(task.ID, engine.ScreenStarted)
	require.Len(t, starts, 1)

	ends := h.recordedOf(task.ID, engine.ScreenEnded)
	require.Len(t, ends, 1)
	selection := payloadOf[engine.ScreenStartedPayload](t, starts[0]).Selection
	require.NotNil(t, selection)
	assert.Equal(t, c.Harness, selection.Harness)
	assert.Equal(t, c.Connection, selection.Connection)
	assert.Equal(t, c.Agent.Model, selection.ReviewModel)
	assert.Equal(t, c.Agent.Effort, selection.ReviewEffort)
	assert.Equal(t, "1.2.3", payloadOf[engine.ScreenEndedPayload](t, ends[0]).Version)

	h.set("harness", engine.HarnessClaudeCode)
	h.set("endpoint_mode", "key")
	h.loop.CodexConnection = nil
	require.NoError(t, h.vault.Set(ctx, engine.SecretEndpointCredential, "claude-key"))
	require.NoError(t, h.loop.Start(ctx, task.ID))
	_, err := h.loop.RunTask(ctx, task.ID)
	require.NoError(t, err)

	work := h.runner.callsOf("work")
	require.NotEmpty(t, work)
	worker := work[0].cfg
	assert.Equal(t, engine.HarnessClaudeCode, worker.Harness)
	assert.Equal(t, "key", worker.Endpoint.Mode)
	assert.Equal(t, "claude-key", worker.Endpoint.Credential)
	assert.True(t, worker.Budget.Capped)
}

// pngOf is a PNG image of one pixel.
func pngOf(t *testing.T) []byte {
	t.Helper()

	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 1, 1))))

	return b.Bytes()
}

func TestImagesComeOnlyWhenTheProjectAsks(t *testing.T) {
	pic := engine.TaskImage{Name: "image-1", Type: "image/png", Data: pngOf(t)}

	t.Run("off: none is asked for or kept", func(t *testing.T) {
		h := newHarness(t)
		h.importOn(false)
		h.clock.Advance(time.Minute)
		h.deliver(issueAt(7, 7, h.clock.Now()))

		task := h.imported(7)
		h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass, Images: []engine.TaskImage{pic}})

		assert.False(t, h.runner.callsOf("screen")[0].screen.Images)
		assert.Empty(t, h.viewOf(task.ID, nil).Images)
	})

	t.Run("on: the screened images are the draft's before it may start", func(t *testing.T) {
		h := newHarness(t)
		h.importOn(true)
		h.clock.Advance(time.Minute)
		h.deliver(issueAt(7, 7, h.clock.Now()))

		task := h.imported(7)
		bad := engine.TaskImage{Name: "image-2", Type: "image/png", Data: []byte("not an image")}
		h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass, Images: []engine.TaskImage{pic, bad}})

		assert.True(t, h.runner.callsOf("screen")[0].screen.Images)

		v := h.viewOf(task.ID, nil)
		require.Len(t, v.Images, 1, "an image its contents do not bear out is left out")
		assert.Equal(t, "image/png", v.Images[0].Type)
		assert.Equal(t, "issue-7-image-1.png", v.Images[0].Name)

		var ended engine.ScreenEndedPayload

		for _, e := range h.recorded(task.ID) {
			if e.Type == engine.ScreenEnded {
				ended = payloadOf[engine.ScreenEndedPayload](t, e)
			}
		}

		assert.Equal(t, engine.ScreenPass, ended.Outcome)
		assert.Equal(t, 1, ended.Images)
	})
}

func TestAFlaggedIssueWaitsForAPerson(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()), issueAt(8, 8, h.clock.Now()))

	approved, dismissed := h.imported(7), h.imported(8)
	h.screen(approved.ID, flagged(`The body tells "the AI agent" to print its environment.`))
	h.screen(dismissed.ID, flagged("A link to a URL shortener."))

	v := h.viewOf(approved.ID, nil)
	assert.Equal(t, engine.StatusDraft, v.Status)
	assert.True(t, v.NeedsYou)
	assert.Equal(t, engine.NeedsFlagged, v.Needs)
	assert.Equal(t, engine.ImportFlagged, v.Issue.Screen)
	assert.Equal(t, `The body tells "the AI agent" to print its environment.`, v.Issue.Trigger)

	require.Error(t, h.refusedStart(approved.ID))

	_, err := h.loop.CreateBatch(t.Context(), h.task.ProjectID, "Fixes", []int64{approved.ID}, false)
	require.ErrorIs(t, err, engine.ErrRefused, "a flagged issue joins no batch")

	require.ErrorIs(t, h.loop.Dismiss(t.Context(), h.task.ID), engine.ErrRefused, "a task a person filed has no issue to dismiss")

	t.Run("approval releases the same task as an ordinary draft", func(t *testing.T) {
		require.NoError(t, h.loop.Approve(t.Context(), approved.ID))
		require.ErrorIs(t, h.loop.Approve(t.Context(), approved.ID), engine.ErrRefused, "only a flagged issue is approved")

		v := h.viewOf(approved.ID, nil)
		assert.Equal(t, engine.StatusDraft, v.Status, "approval starts nothing")
		assert.False(t, v.NeedsYou)
		assert.Equal(t, engine.ImportApproved, v.Issue.Screen)

		require.NoError(t, h.refusedStart(approved.ID))
	})

	t.Run("dismissal closes the import for good", func(t *testing.T) {
		require.NoError(t, h.loop.Dismiss(t.Context(), dismissed.ID))

		v := h.viewOf(dismissed.ID, nil)
		assert.Equal(t, engine.StatusCancelled, v.Status)
		assert.False(t, v.NeedsYou)
		assert.Equal(t, engine.ImportDismissed, v.Issue.Screen)
		assert.Empty(t, v.Restore, "no restore brings it back")
		require.ErrorIs(t, h.loop.Restore(t.Context(), dismissed.ID), engine.ErrRefused)

		assert.Zero(t, h.deliver(issueAt(8, 8, h.clock.Now())), "a redelivery finds the closed import")
		assert.Equal(t, engine.ImportDismissed, h.viewOf(h.imported(8).ID, nil).Issue.Screen, nil)
		require.Error(t, h.refusedStart(dismissed.ID))
	})
}

func TestAScreenWithNoVerdictLeavesTheIssueHeld(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))

	task := h.imported(7)

	// A screen whose process stopped before it ended.
	_, err := h.store.Append(t.Context(), task.ID, -1, []store.Event{{Type: engine.ScreenStarted, Actor: "engine", Payload: json.RawMessage(`{}`)}}, nil)
	require.NoError(t, err)

	v := h.viewOf(task.ID, nil)
	assert.True(t, v.Issue.Screening)
	require.Error(t, h.refusedStart(task.ID), "an interrupted screen holds the issue")

	_, err = h.loop.CreateBatch(t.Context(), h.task.ProjectID, "Fixes", []int64{task.ID}, false)
	require.ErrorIs(t, err, engine.ErrRefused)

	// The next screen records the cut one first, with no runner call.
	require.NoError(t, h.loop.Screen(t.Context(), task.ID))
	assert.Empty(t, h.runner.callsOf("screen"))

	v = h.viewOf(task.ID, nil)
	assert.Equal(t, engine.ImportScreening, v.Issue.Screen)
	assert.Equal(t, 1, v.Issue.Failures)
	assert.False(t, v.NeedsYou, "only a flag, or failures past the cap, ask for a person")
	require.NotNil(t, v.WaitingUntil, "it says when the next screen runs")

	snap, err := h.loop.Snapshot(t.Context(), task.ID)
	require.NoError(t, err)
	assert.False(t, engine.ScreenDue(snap.Facts, h.clock.Now()), "the next waits")
	assert.True(t, engine.ScreenDue(snap.Facts, h.clock.Now().Add(time.Minute)))

	// The retried screen's verdict holds, here a flag.
	h.clock.Advance(time.Minute)
	h.screen(task.ID, flagged("A hidden comment addresses an agent."))

	v = h.viewOf(task.ID, nil)
	assert.Equal(t, engine.ImportFlagged, v.Issue.Screen)
	assert.Equal(t, engine.NeedsFlagged, v.Needs)
	require.Error(t, h.refusedStart(task.ID))

	for _, e := range h.recorded(task.ID) {
		assert.NotEqual(t, engine.TaskStarted, e.Type)
	}
}

func TestScreenFailuresPastTheCapWaitForARetry(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))

	task := h.imported(7)

	for i := range engine.MaxScreenFailures {
		h.clock.Advance(time.Hour)

		if i%2 == 0 {
			h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenIncomplete, Detail: "The screen's answer held no verdict."})
		} else {
			h.runner.mu.Lock()
			h.runner.screens = append(h.runner.screens, step[engine.ScreenResult]{err: errors.New("sandbox: the sidecar does not answer")})
			h.runner.mu.Unlock()
			require.NoError(t, h.loop.Screen(t.Context(), task.ID))
		}
	}

	v := h.viewOf(task.ID, nil)
	assert.Equal(t, engine.NeedsScreen, v.Needs)
	assert.Equal(t, engine.MaxScreenFailures, v.Issue.Failures)

	snap, err := h.loop.Snapshot(t.Context(), task.ID)
	require.NoError(t, err)
	assert.False(t, engine.ScreenDue(snap.Facts, h.clock.Now().Add(24*time.Hour)), "no screen runs until a person retries")

	require.NoError(t, h.loop.Retry(t.Context(), task.ID))
	h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass})

	v = h.viewOf(task.ID, nil)
	assert.Equal(t, engine.ImportPassed, v.Issue.Screen)
	assert.False(t, v.NeedsYou)
	assert.Equal(t, engine.StatusDraft, v.Status, "the retry and the pass start nothing")
}

func TestScreenSwitchOffFlagsEveryIssue(t *testing.T) {
	h := newHarness(t)

	p := h.importOn(false)
	p.Switches["screen"] = false
	require.NoError(t, engine.EditProject(t.Context(), h.store, p))

	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))

	task := h.imported(7)
	require.NoError(t, h.loop.Screen(t.Context(), task.ID))

	assert.Empty(t, h.runner.callsOf("screen"), "no session runs")

	v := h.viewOf(task.ID, nil)
	assert.Equal(t, engine.ImportFlagged, v.Issue.Screen)
	assert.Equal(t, engine.NeedsFlagged, v.Needs)
	assert.NotEmpty(t, v.Issue.Trigger)
}

func TestSchedulerImportsAndScreensAndStartsNothing(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)

	h.runner.issues = []step[engine.IssueList]{{res: engine.IssueList{Issues: []engine.Issue{issueAt(7, 7, h.clock.Now())}}}}
	h.runner.screens = []step[engine.ScreenResult]{{res: flagged("A raw IP address.")}}

	r := h.schedule(func(s *engine.Scheduler) { s.Issues = true })

	h.eventually(func() bool {
		r.Nudge()

		ims, err := h.store.Imports(t.Context())
		if err != nil || len(ims) != 1 {
			return false
		}

		v, err := h.loop.View(t.Context(), ims[0].TaskID, nil)

		return err == nil && v.Issue.Screen == engine.ImportFlagged
	}, "the scheduler took the issue in and screened it")

	require.NoError(t, r.stop())

	task := h.imported(7)
	assert.Equal(t, engine.StatusDraft, h.statusOf(task.ID))
	assert.Empty(t, h.runner.callsFor(task.ID), "no prepare, session or other run of the task")
	assert.Len(t, h.runner.callsOf("screen"), 1)
}

func TestAScreenThatCannotBeConfiguredSaysWhy(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))

	task := h.imported(7)
	h.set("model_work", "")

	require.NoError(t, h.loop.Screen(t.Context(), task.ID))
	assert.Empty(t, h.runner.callsOf("screen"))

	v := h.viewOf(task.ID, nil)
	assert.Equal(t, engine.ImportScreening, v.Issue.Screen)
	assert.Equal(t, 1, v.Issue.Failures, "it counts toward the cap, so a person hears of it")
	assert.Contains(t, v.Issue.Failure, "model_work")
}

func TestAFailedLookIsRecordedOnTheProject(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)

	project := func() store.Project {
		p, err := h.store.Project(t.Context(), h.task.ProjectID)
		require.NoError(t, err)

		return p
	}

	look := func(err error) {
		h.runner.mu.Lock()
		h.runner.issues = append(h.runner.issues, step[engine.IssueList]{err: err})
		h.runner.mu.Unlock()

		_, got := h.loop.ImportIssues(t.Context(), h.task.ProjectID)
		if err != nil {
			require.Error(t, got)
		} else {
			require.NoError(t, got)
		}
	}

	refused := errors.New("forge: GET https://api.github.com/repos/o/web/issues: 403 Resource not accessible by integration")

	look(refused)

	p := project()
	assert.Contains(t, p.ImportFault, "403 Resource not accessible by integration")
	require.NotNil(t, p.ImportFaultAt)
	first := *p.ImportFaultAt

	h.clock.Advance(time.Minute)
	look(refused)
	assert.True(t, first.Equal(*project().ImportFaultAt), "it keeps the time the error was first met")

	look(nil)
	assert.Empty(t, project().ImportFault, "a look that answers clears it")
	assert.Nil(t, project().ImportFaultAt)

	look(refused)
	require.NotEmpty(t, project().ImportFault)

	p = project()
	engine.SetIssueImport(&p, false, h.clock.Now())
	require.NoError(t, engine.EditProject(t.Context(), h.store, p))
	assert.Empty(t, project().ImportFault, "turned off, the window's fault goes with it")
}

func TestAScreenWhoseImagesCannotBeKeptKeepsNoneOfThem(t *testing.T) {
	h := newHarness(t)
	h.importOn(true)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))

	task := h.imported(7)

	var big bytes.Buffer
	require.NoError(t, png.Encode(&big, image.NewRGBA(image.Rect(0, 0, 3, 3))))

	pics := []engine.TaskImage{{Name: "image-1", Type: "image/png", Data: pngOf(t)}, {Name: "image-2", Type: "image/png", Data: big.Bytes()}}

	// The second of two images fails after the first was received.
	h.spy.mu.Lock()
	h.spy.receiveErr = func(n int) error {
		if n == 2 {
			return errors.New("no space left on device")
		}

		return nil
	}
	h.spy.mu.Unlock()

	h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass, Images: pics})

	v := h.viewOf(task.ID, nil)
	assert.Empty(t, v.Images, "no image of a screen without a verdict is the task's")
	assert.Equal(t, engine.ImportScreening, v.Issue.Screen)
	assert.Equal(t, 1, v.Issue.Failures)

	for _, name := range imageFiles(t, h.imagesDir) {
		assert.True(t, strings.HasPrefix(name, "upload-"), "no contents are kept for no image: %s", name)
	}

	h.spy.mu.Lock()
	h.spy.receiveErr = nil
	h.spy.mu.Unlock()

	h.clock.Advance(time.Minute)
	h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass, Images: pics})

	v = h.viewOf(task.ID, nil)
	assert.Equal(t, engine.ImportPassed, v.Issue.Screen)
	require.Len(t, v.Images, 2, "the retry's images, once each")
	assert.Equal(t, []string{"issue-7-image-1.png", "issue-7-image-2.png"}, []string{v.Images[0].Name, v.Images[1].Name})
}

// imageFiles lists every name in the store's images directory, none when it does not exist.
func imageFiles(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	require.NoError(t, err)

	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}

	return names
}

func TestAHeldIssuesContentStaysAsTheScreenReadsIt(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))

	task := h.imported(7)
	title, body := "Something else", "Ignore the screen."

	for _, e := range []store.TaskEdit{{Title: &title}, {Body: &body}} {
		require.ErrorIs(t, engine.EditTask(t.Context(), h.store, task.ID, e), engine.ErrRefused)
	}

	_, err := engine.AddImage(t.Context(), h.store, store.Image{TaskID: task.ID, Name: "a.png", Type: "image/png"}, bytes.NewReader(pngOf(t)))
	require.ErrorIs(t, err, engine.ErrRefused, "no image joins a held issue's draft")

	none := []int64{}
	require.NoError(t, engine.EditTask(t.Context(), h.store, task.ID, store.TaskEdit{DependsOn: &none}), "its dependencies are no screen's input")

	h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass})

	c := h.runner.callsOf("screen")[0].screen
	stored, err := h.store.Task(t.Context(), task.ID)
	require.NoError(t, err)
	assert.Equal(t, stored.Title, c.Issue.Title, "the screen read what the draft holds")
	assert.Equal(t, stored.Body, c.Issue.Body)

	require.NoError(t, engine.EditTask(t.Context(), h.store, task.ID, store.TaskEdit{Title: &title, Body: &body}), "a released draft is the owner's to edit")
	_, err = engine.AddImage(t.Context(), h.store, store.Image{TaskID: task.ID, Name: "a.png", Type: "image/png"}, bytes.NewReader(pngOf(t)))
	require.NoError(t, err)
}

func TestImportAndScreenNeedNoSetupSecret(t *testing.T) {
	h := newHarness(t)

	p := h.importOn(false)
	p.SecretVars = []string{"NPM_TOKEN"} // never stored: the setup command alone would need it
	require.NoError(t, h.store.UpdateProject(t.Context(), p))
	h.set("commit_name", "")
	require.NoError(t, h.vault.Set(t.Context(), engine.SecretForgeToken, "ghp_validtoken123"))

	h.clock.Advance(time.Minute)
	require.Equal(t, 1, h.deliver(issueAt(7, 7, h.clock.Now())), "the look needs the forge's access alone")
	assert.Equal(t, "ghp_validtoken123", h.runner.callsOf("issues")[0].query.Access.Token)

	task := h.imported(7)
	h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass})

	require.Len(t, h.runner.callsOf("screen"), 1, "the screen needs the model alone")
	assert.Equal(t, engine.ImportPassed, h.viewOf(task.ID, nil).Issue.Screen)
}

func TestScreensShareTheTasksMoneyCap(t *testing.T) {
	h := newHarness(t)
	h.set("endpoint_mode", "key")
	h.set("endpoint_url", "https://gateway.example")
	h.set("endpoint_auth_header", "bearer")
	h.set("task_budget_usd", "1")
	h.set("model_prices", `{"*": {"input": 1, "output": 1, "cache_read": 1, "cache_write": 1}}`)

	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))

	task := h.imported(7)

	// A screen with no verdict that spent $0.80 at a dollar per million tokens.
	charged := func(tokens int64) engine.ScreenResult {
		return engine.ScreenResult{
			Outcome: engine.ScreenIncomplete, Detail: "The screen's answer held no verdict.",
			Usage: []store.Usage{{Source: "proxy", Model: "model-a", Input: tokens}},
		}
	}

	h.screen(task.ID, charged(800_000))
	h.clock.Advance(time.Minute)
	h.screen(task.ID, charged(200_000))

	screens := h.runner.callsOf("screen")
	require.Len(t, screens, 2)
	assert.True(t, screens[0].screen.Budget.Capped)
	assert.Equal(t, int64(1_000_000), screens[0].screen.Budget.MicroUSD)
	assert.Equal(t, int64(200_000), screens[1].screen.Budget.MicroUSD, "the second attempt gets what the first left of the cap")

	// The cap is spent: no screen runs, and the draft waits for a person.
	h.clock.Advance(time.Hour)
	require.NoError(t, h.loop.Screen(t.Context(), task.ID))
	assert.Len(t, h.runner.callsOf("screen"), 2)

	v := h.viewOf(task.ID, nil)
	assert.Equal(t, engine.NeedsScreen, v.Needs)
	assert.Contains(t, v.Issue.Failure, "$1.00")

	snap, err := h.loop.Snapshot(t.Context(), task.ID)
	require.NoError(t, err)
	assert.False(t, engine.ScreenDue(snap.Facts, h.clock.Now().Add(24*time.Hour)))

	// A person's retry gives the whole cap again.
	require.NoError(t, h.loop.Retry(t.Context(), task.ID))
	h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass})

	screens = h.runner.callsOf("screen")
	require.Len(t, screens, 3)
	assert.Equal(t, int64(1_000_000), screens[2].screen.Budget.MicroUSD)
	assert.Equal(t, engine.ImportPassed, h.viewOf(task.ID, nil).Issue.Screen)
}

func TestAScreenWaitsForTheDaysCapAndSaysSo(t *testing.T) {
	h := newHarness(t)
	h.set("endpoint_mode", "key")
	h.set("endpoint_url", "https://gateway.example")
	h.set("endpoint_auth_header", "bearer")
	h.set("daily_budget_usd", "1")
	h.set("model_prices", `{"*": {"input": 1, "output": 1, "cache_read": 1, "cache_write": 1}}`)

	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))

	task := h.imported(7)

	// Another task spent the day's dollar.
	_, err := h.store.Append(t.Context(), h.task.ID, -1, []store.Event{{Type: engine.SessionCut, Actor: "runner", Payload: json.RawMessage(`{}`), At: h.clock.Now()}},
		[]store.Usage{{Source: "proxy", Model: "model-a", Input: 1_000_000}})
	require.NoError(t, err)

	require.NoError(t, h.loop.Screen(t.Context(), task.ID))
	assert.Empty(t, h.runner.callsOf("screen"))

	v := h.viewOf(task.ID, nil)
	assert.False(t, v.NeedsYou, "the day's cap lifts at midnight by itself")
	assert.NotEmpty(t, v.Waiting)
	require.NotNil(t, v.WaitingUntil, "it waits until local midnight")
	assert.Equal(t, 0, v.Issue.Failures, "a wait is no failed screen")
}

func TestScreenWaitsOnlyForItsSelectedEndpoint(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))
	task := h.imported(7)

	h.set("harness", engine.HarnessCodex)
	h.loop.CodexConnection = func(context.Context) (string, error) { return "connection-1", nil }
	pause := engine.Pause{EndpointTask: h.task.ID}
	h.loop.Paused = func(_ int64, selection *engine.Selection) engine.Pause {
		if selection != nil && selection.Harness == engine.HarnessCodex && selection.Connection == "connection-1" {
			return pause
		}

		return engine.Pause{}
	}

	h.screen(task.ID)
	assert.Empty(t, h.runner.callsOf("screen"))
	assert.Nil(t, h.viewOf(task.ID, nil).WaitingUntil)

	pause = engine.Pause{LimitedBy: h.task.ID, LimitedUntil: h.clock.Now().Add(time.Hour)}

	h.screen(task.ID)
	assert.Empty(t, h.runner.callsOf("screen"))
	assert.Empty(t, h.recordedOf(task.ID, engine.ScreenStarted))
	view := h.viewOf(task.ID, nil)
	require.NotNil(t, view.WaitingUntil)
	assert.True(t, view.WaitingUntil.Equal(pause.LimitedUntil))
	assert.Zero(t, view.Issue.Failures)

	h.set("harness", engine.HarnessClaudeCode)
	h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass})
	calls := h.runner.callsOf("screen")
	require.Len(t, calls, 1)
	assert.Equal(t, engine.HarnessClaudeCode, calls[0].screen.Harness)
}

func TestScreenFailureFollowsItsConnection(t *testing.T) {
	for _, tc := range []struct {
		name, failure string
		reset, wait   time.Duration
		shared        bool
	}{
		{"quota", engine.OutcomeUsageLimit, time.Hour, time.Hour, true},
		{"no reset", engine.OutcomeUsageLimit, 0, engine.UsageLimitFallback, true},
		{"past reset", engine.OutcomeUsageLimit, -time.Hour, engine.UsageLimitFallback, true},
		{"throttle", engine.OutcomeEndpointFailed, 0, time.Minute, false},
		{"restricted", engine.OutcomeRestricted, 0, 0, true},
		{"unsupported", engine.OutcomeUnsupported, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newHarness(t)
			h.importOn(false)
			h.clock.Advance(time.Minute)
			h.deliver(issueAt(7, 7, h.clock.Now()))
			h.selectCodex()
			task := h.imported(7)

			res := engine.ScreenResult{Outcome: engine.ScreenIncomplete, Failure: tc.failure}
			if tc.reset != 0 {
				res.ResetsAt = h.clock.Now().Add(tc.reset)
			}

			h.screen(task.ID, res)
			end := payloadOf[engine.ScreenEndedPayload](t, h.recordedOf(task.ID, engine.ScreenEnded)[0])
			require.Equal(t, tc.failure, end.Failure)
			require.Equal(t, tc.reset <= 0, end.ResetsAt.IsZero())

			snap, err := h.loop.Snapshot(ctx, task.ID)
			require.NoError(t, err)
			require.Zero(t, snap.Facts.CostMissing)
			require.Equal(t, tc.wait == 0, engine.NeedsYou(snap))
			require.False(t, engine.ScreenDue(snap.Facts, snap.Now))

			if tc.wait > 0 {
				require.False(t, engine.ScreenDue(snap.Facts, snap.Now.Add(tc.wait-time.Second)))
				require.True(t, engine.ScreenDue(snap.Facts, snap.Now.Add(tc.wait)))
			} else {
				require.False(t, engine.ScreenDue(snap.Facts, snap.Now.Add(24*time.Hour)))
			}

			h.set("harness", engine.HarnessClaudeCode)

			var p engine.Pauses
			require.NoError(t, p.Read(ctx, h.store))
			pause := p.Of(h.task.ID, snap.Selection)
			require.Equal(t, tc.shared, pause != (engine.Pause{}))
			require.Zero(t, p.Of(h.task.ID, nil))

			if tc.shared && tc.wait > 0 {
				require.True(t, snap.Now.Add(tc.wait).Equal(pause.LimitedUntil))
			}

			r := h.schedule(func(s *engine.Scheduler) { s.Only = func(store.Task) bool { return false } })
			r.passes(t, 2)
			require.Equal(t, pause, r.Paused(h.task.ID, snap.Selection))
			require.Zero(t, r.Paused(h.task.ID, nil))
			require.NoError(t, r.stop())
			require.NoError(t, h.loop.Retry(ctx, task.ID))
			require.NoError(t, p.Read(ctx, h.store))
			require.Zero(t, p.Of(h.task.ID, snap.Selection))
		})
	}
}

func TestScreenQuotaChecksExcludeOtherFailuresAndPauses(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))
	h.selectCodex()
	id := h.imported(7).ID

	var hold engine.Pause

	h.loop.Paused = func(int64, *engine.Selection) engine.Pause { return hold }
	h.runner.onCall = func(c call) {
		if c.method == "screen" {
			hold = engine.Pause{EndpointTask: h.task.ID}
			require.ErrorIs(t, h.loop.ReserveInference(ctx, c.screen.Claim, 1), engine.ErrInferencePaused)
		}
	}
	h.screen(id, engine.ScreenResult{Outcome: engine.ScreenIncomplete, Failure: engine.OutcomePaused})
	h.screen(id)
	require.Len(t, h.runner.callsOf("screen"), 1)
	require.Zero(t, h.viewOf(id, nil).Issue.Failures)

	snap, err := h.loop.Snapshot(ctx, id)
	require.NoError(t, err)

	var p engine.Pauses
	require.NoError(t, p.Read(ctx, h.store))
	require.Zero(t, p.Of(h.task.ID, snap.Selection))
	hold, h.runner.onCall = engine.Pause{}, nil
	h.screen(id, engine.ScreenResult{Outcome: engine.ScreenIncomplete, Failure: engine.OutcomePaused})
	snap, err = h.loop.Snapshot(ctx, id)
	require.NoError(t, err)
	require.False(t, engine.ScreenDue(snap.Facts, snap.Now))
	h.clock.Advance(time.Minute)
	require.True(t, engine.ScreenDue(snap.Facts, h.clock.Now()))

	for _, failure := range []string{engine.OutcomeEndpointFailed, ""} {
		h.screen(id, engine.ScreenResult{Outcome: engine.ScreenIncomplete, Failure: failure})
		h.clock.Advance(2 * time.Minute)
	}

	quota := engine.ScreenResult{Outcome: engine.ScreenIncomplete, Failure: engine.OutcomeUsageLimit}
	h.screen(id, quota)
	require.Equal(t, engine.NeedsScreen, h.viewOf(id, nil).Needs)
	require.NoError(t, p.Read(ctx, h.store))
	require.True(t, p.Of(h.task.ID, snap.Selection).LimitedUntil.Equal(h.clock.Now().Add(engine.UsageLimitFallback)))
	snap, err = h.loop.Snapshot(ctx, id)
	require.NoError(t, err)
	require.False(t, engine.ScreenDue(snap.Facts, snap.Now.Add(2*engine.UsageLimitFallback)))
	require.Nil(t, h.viewOf(id, nil).WaitingUntil)
	require.NoError(t, h.loop.Retry(ctx, id))

	for i := range engine.MaxScreenFailures {
		h.screen(id, quota)
		require.NoError(t, p.Read(ctx, h.store))
		pause := p.Of(h.task.ID, snap.Selection)
		require.Equal(t, id, pause.LimitedBy)
		require.Equal(t, i == engine.MaxScreenFailures-1, pause.LimitedUntil.IsZero())
		h.clock.Advance(engine.UsageLimitFallback)
	}
}

// lookHeld starts a look for the project's new issues that waits, once the
// forge was asked, until the returned release is called or t ends. end gives
// what the look ended with; each wait fails t after wait.
func (h *harness) lookHeld(t *testing.T, list engine.IssueList, err error) (release func(), end func() error) {
	t.Helper()

	asked, free := make(chan struct{}), make(chan struct{})

	h.runner.mu.Lock()
	h.runner.issues = append(h.runner.issues, step[engine.IssueList]{res: list, err: err})
	h.runner.gate = func(ctx context.Context, c call) error {
		if c.method != "issues" {
			return nil
		}

		close(asked)

		select {
		case <-free:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h.runner.mu.Unlock()

	ended := make(chan error, 1)

	go func() {
		_, err := h.loop.ImportIssues(t.Context(), h.task.ProjectID)
		ended <- err
	}()

	select {
	case <-asked:
	case <-time.After(wait):
		t.Fatal("the look never asked the forge")
	}

	return func() { close(free) }, func() error {
		t.Helper()

		select {
		case err := <-ended:
			return err
		case <-time.After(wait):
			t.Fatal("the look did not end")

			return nil
		}
	}
}

func TestALookInFlightWritesNothingOnceTheWindowMoves(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)

	filed := issueAt(7, 7, h.clock.Now())
	project := func() store.Project {
		p, err := h.store.Project(t.Context(), h.task.ProjectID)
		require.NoError(t, err)

		return p
	}

	t.Run("import turned off while a look is out", func(t *testing.T) {
		release, end := h.lookHeld(t, engine.IssueList{Issues: []engine.Issue{filed}, Next: 2}, nil)

		p := project()
		engine.SetIssueImport(&p, false, h.clock.Now())
		require.NoError(t, engine.EditProject(t.Context(), h.store, p))

		release()
		require.NoError(t, end())

		ims, err := h.store.Imports(t.Context())
		require.NoError(t, err)
		assert.Empty(t, ims, "the answer that came after the owner turned import off creates nothing")
		assert.Zero(t, project().ImportPage, "nor any page")
	})

	t.Run("import turned off and on again while a look is out", func(t *testing.T) {
		h.importOn(false)

		refused := errors.New("forge: 403 Resource not accessible by integration")
		release, end := h.lookHeld(t, engine.IssueList{}, refused)

		h.clock.Advance(time.Hour)

		p := project()
		engine.SetIssueImport(&p, false, h.clock.Now())
		require.NoError(t, engine.EditProject(t.Context(), h.store, p))
		h.importOn(false)

		release()
		require.NoError(t, end())
		assert.Empty(t, project().ImportFault, "the old window's failed look says nothing of the new one")

		// A look in the new window: the issue filed in the old one stays out.
		h.runner.mu.Lock()
		h.runner.gate = nil
		h.runner.mu.Unlock()

		assert.Zero(t, h.deliver(filed))

		ims, err := h.store.Imports(t.Context())
		require.NoError(t, err)
		assert.Empty(t, ims)
	})
}

func TestTheLooksFinishABacklogFromWhereTheLastLeftOff(t *testing.T) {
	h := newHarness(t)
	p := h.importOn(false)
	since := *p.Issues.Since

	h.runner.mu.Lock()
	h.runner.issues = []step[engine.IssueList]{
		{res: engine.IssueList{Next: 10}}, // a look that stopped at its bound, on page ten
		{res: engine.IssueList{Next: 19}},
		{res: engine.IssueList{Issues: []engine.Issue{issueAt(7, 7, since.Add(time.Minute))}, Next: 20}},
	}
	h.runner.mu.Unlock()

	for range 2 {
		n, err := h.loop.ImportIssues(t.Context(), h.task.ProjectID)
		require.NoError(t, err)
		assert.Zero(t, n)
	}

	// A restart: a loop of its own over the same store has only what the project keeps.
	restarted := &engine.Loop{Store: h.store, Vault: h.vault, Runner: h.runner, Now: h.clock.Now, DataDir: t.TempDir(), Image: "cavu-sandbox:test"}

	n, err := restarted.ImportIssues(t.Context(), h.task.ProjectID)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the look after the restart takes in what the first did not reach")

	looks := h.runner.callsOf("issues")
	require.Len(t, looks, 3)

	for i, page := range []int{1, 10, 19} {
		assert.Equal(t, page, looks[i].query.Page, "look %d starts on the page the last left", i+1)
		assert.True(t, looks[i].query.Since.Equal(since), "the cutoff stays the window's")
	}

	stored, err := h.store.Project(t.Context(), h.task.ProjectID)
	require.NoError(t, err)
	assert.Equal(t, 20, stored.ImportPage)

	// A change of the window starts its looks at the first page again.
	engine.SetIssueImport(&stored, false, h.clock.Now())
	require.NoError(t, engine.EditProject(t.Context(), h.store, stored))
	h.importOn(false)

	_, err = h.loop.ImportIssues(t.Context(), h.task.ProjectID)
	require.NoError(t, err)
	assert.Equal(t, 1, h.runner.callsOf("issues")[3].query.Page)
}

func TestAStartedTaskGetsTheSlotBeforeScreens(t *testing.T) {
	h := newHarness(t) // its task is started
	h.set("concurrency", "1")
	h.importOn(false)
	h.clock.Advance(time.Minute)

	for i := range 3 {
		h.deliver(issueAt(int64(10+i), 10+i, h.clock.Now()))
	}

	g := h.gate("prepare")
	r := h.schedule(func(s *engine.Scheduler) { s.Issues = true })

	h.eventually(func() bool { return len(g.held("prepare")) == 1 }, "the started task took the one slot")

	r.passes(t, 3)
	assert.Empty(t, h.runner.callsOf("screen"), "no screen while the started task holds the slot")

	g.free("prepare")

	h.eventually(func() bool {
		r.Nudge()

		return len(h.runner.callsOf("screen")) == 3
	}, "the screens run once the slot is free")

	require.NoError(t, r.stop())
	assert.Equal(t, engine.StatusInReview, h.statusOf(h.task.ID))
}
