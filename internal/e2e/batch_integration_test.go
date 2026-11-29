//go:build integration

package e2e

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/prompts"
	"github.com/mhersson/cavu/internal/testkit/forgefake"
	"github.com/mhersson/cavu/internal/testkit/gitrepo"
	"github.com/mhersson/cavu/internal/testkit/mockapi"
)

// addFile is a session's model call that commits the file NAME.txt, which holds NAME.
func addFile(name string) mockapi.Step {
	return mockapi.Step{Tool: "Bash", Input: map[string]any{
		"command": fmt.Sprintf("echo %[1]s > %[1]s.txt && git add %[1]s.txt && git commit -qm 'docs(notes): add %[1]s'", name),
	}}
}

// apiBatch is what the test reads of a batch as the API gives it.
type apiBatch struct {
	ID            int64
	Version       int64
	Status        string
	Verified      int
	Marks         []string
	TaskIDs       []int64 `json:"task_ids"`
	Complete      bool
	Needs         string
	NeedsTask     *int64 `json:"needs_task"`
	NeedsPosition *int   `json:"needs_position"`
	StopReason    string `json:"stop_reason"`
	Ready         bool   `json:"pull_request_ready"`
	Branch        string
	PullRequest   *struct {
		Number       int
		Branch, Head string
		State        string
	} `json:"pull_request"`
}

// TestBatchRunsToItsMerge runs a batch of three through the routes against the
// fake GitHub: the second task fails its verify, a person skips it, the third
// starts from the first's commit, and the merge of the one pull request ends it.
func TestBatchRunsToItsMerge(t *testing.T) {
	t.Parallel()

	// One session a task, the second's change the one the verify refuses.
	mock := mockapi.Start(t, []mockapi.Step{addFile("one"), done, addFile("bad"), done, addFile("three"), done})
	in := setup(t, mock.HostURL())
	fake, bare := in.forge()
	s := in.serve()

	defer s.stop()

	// The setup fails anywhere but at the base commit. The verify fails on
	// bad.txt, and passes three.txt only beside one.txt. With no CI, the
	// complete batch's pull request is marked ready at the first look.
	s.projectOf(map[string]any{
		"name": "notes", "setup_command": `test "$(git rev-parse HEAD)" = "$CAVU_BASE_COMMIT" && test ! -e one.txt`,
		"verify_command": verify + " && test ! -e bad.txt && { test ! -e three.txt || test -e one.txt; }",
		"no_ci":          true, "switches": map[string]bool{"readiness": false, "review": false, "verify_fix": false},
	})

	tasks := make([]int64, 3)

	for i, title := range []string{"Add one", "Add bad", "Add three"} {
		var a apiTask

		s.call(http.MethodPost, "/api/tasks", map[string]any{"project": "notes", "title": title}, http.StatusCreated, &a)
		tasks[i] = a.ID
	}

	var b apiBatch

	s.call(http.MethodPost, "/api/batches", map[string]any{"project": "notes", "name": "Three notes", "tasks": tasks, "start": true}, http.StatusCreated, &b)
	require.Equal(t, "running", b.Status)

	id := b.ID
	until := func(ok func() bool) {
		t.Helper()

		within(t, 2*patience, func() (bool, string) {
			b = apiBatch{}
			body := s.call(http.MethodGet, fmt.Sprintf("/api/batches/%d", id), nil, http.StatusOK, &b)

			return ok(), body
		})
	}

	// The second task stops the batch: one item that needs a person, on it, and
	// a draft pull request with the first's change.
	until(func() bool { return b.Status == "blocked" || b.Complete })
	require.Equal(t, []string{"verified", "blocked", "waiting"}, b.Marks, b.StopReason)
	assert.Equal(t, engine.StopVerifyFailed, b.StopReason)
	assert.Equal(t, engine.ClearRetry, b.Needs)
	assert.Equal(t, &tasks[1], b.NeedsTask)
	assert.Equal(t, new(2), b.NeedsPosition)

	var needs struct{ Tasks []apiTask }

	s.call(http.MethodGet, "/api/tasks?needs_you=true", nil, http.StatusOK, &needs)
	require.Len(t, needs.Tasks, 1, "one item needs a person")
	assert.Equal(t, tasks[1], needs.Tasks[0].ID)

	pulls := fake.Pulls()
	require.Len(t, pulls, 1, "one pull request for the batch")
	assert.True(t, pulls[0].Draft, "a batch that is not complete keeps its pull request a draft")
	assert.Len(t, modelCalls(mock), 4, "nothing runs for the third task while the batch is stopped")

	s.call(http.MethodPost, fmt.Sprintf("/api/batches/%d/actions", id), map[string]any{"action": "skip", "version": b.Version}, http.StatusOK, &b)
	assert.Equal(t, []int64{tasks[0], tasks[2]}, b.TaskIDs)

	// A task is in review from its export, before its publish, so the batch is
	// what is waited on: complete once the third's publish ended its run.
	until(func() bool { return b.Complete || b.Status == "blocked" })
	require.True(t, b.Complete, "the batch stopped at %v: %s", b.Marks, b.StopReason)

	events := [][]apiEvent{s.events(tasks[0]), s.events(tasks[1]), s.events(tasks[2])}
	first := payloads[engine.ExportedPayload](t, events[0], "exported")
	require.Len(t, first, 1, eventLines(events[0]))

	for _, i := range []int{1, 2} {
		assert.Equal(t, []engine.RunStartedPayload{{Reason: "initial", Start: first[0].HeadCommit}},
			payloads[engine.RunStartedPayload](t, events[i], "run_started"), "task %d starts from the first's commit", i+1)
	}

	assert.Greater(t, idOf(t, events[2], "task_started"), idOf(t, events[1], "human_cancelled"), "the third task starts after the skip")

	base := tip(t, bare, "main")
	for _, e := range events {
		prepared := payloads[engine.PreparedPayload](t, e, "prepared")
		require.Len(t, prepared, 1, eventLines(e))
		assert.Equal(t, base, prepared[0].BaseCommit, "each task sets up at the batch's base commit")
	}

	var skipped struct {
		Status string
		Batch  *struct{ ID int64 }
	}

	s.call(http.MethodGet, fmt.Sprintf("/api/tasks/%d", tasks[1]), nil, http.StatusOK, &skipped)
	assert.Equal(t, "cancelled", skipped.Status)
	assert.Nil(t, skipped.Batch, "the skipped task is out of the batch")

	third := payloads[engine.ExportedPayload](t, events[2], "exported")
	require.Len(t, third, 1, eventLines(events[2]))

	commits := strings.Fields(gitrepo.Git(t, bare, "log", "--format=%H", "main.."+b.Branch))
	assert.Equal(t, []string{third[0].HeadCommit, first[0].HeadCommit}, commits, "the branch holds the verified tasks' commits and nothing else")

	// Complete, the pull request is marked ready, its text written once more
	// from the verified tasks' sections.
	until(func() bool { return b.Ready })

	var sections []string

	for _, i := range []int{0, 2} {
		published := payloads[engine.PublishedPayload](t, s.events(tasks[i]), "published")
		require.Len(t, published, 1)
		sections = append(sections, published[0].Section)
	}

	text, err := prompts.Render(prompts.BatchPullRequest, engine.BatchTextData{Name: "Three notes", Tasks: 2, Size: 2, Complete: true, Sections: sections})
	require.NoError(t, err)

	pulls = fake.Pulls()
	require.Len(t, pulls, 1, "one pull request for the batch")
	assert.Equal(t, []forgefake.Pull{{
		Number: b.PullRequest.Number, NodeID: pulls[0].NodeID, Title: "Three notes", Body: text,
		Base: "main", Head: engine.BranchName("Three notes"), State: "open",
	}}, pulls, "the text says the batch is complete and holds the two verified tasks")
	assert.Equal(t, third[0].HeadCommit, b.PullRequest.Head)

	// The merge makes each verified task done, and the batch.
	fake.Merge(b.PullRequest.Number)
	until(func() bool { return b.Status == "done" && slices.Equal(b.Marks, []string{"done", "done"}) })

	for _, i := range []int{0, 2} {
		assert.Equal(t, []engine.MergedPayload{{Batch: "Three notes"}}, payloads[engine.MergedPayload](t, s.events(tasks[i]), "merged"),
			"task %d is done by the batch's merge", i+1)
	}

	var got apiTask

	s.read(tasks[1], &got)
	assert.Equal(t, "cancelled", got.Status, "the skipped task stays cancelled")
}

// TestBatchRunFromTheCommandLine makes a batch of two drafts with the verbs and
// runs it with batch run alone, with no server, against the fake GitHub: both
// tasks are verified, the second from the first's commit, into one draft pull
// request that holds both commits.
func TestBatchRunFromTheCommandLine(t *testing.T) {
	t.Parallel()

	mock := mockapi.Start(t, []mockapi.Step{addFile("one"), done, addFile("two"), done})
	in := setup(t, mock.HostURL())
	fake, bare := in.forge()

	// The verify passes two.txt only beside one.txt. With no CI, a look at the
	// complete batch's pull request would mark it ready.
	in.ok("project", "add", "notes", "--repo", in.repo, "--verify", verify+" && { test ! -e two.txt || test -e one.txt; }")
	in.ok("project", "set", "notes", "--switch", "readiness=off", "--switch", "review=off", "--no-ci", "on")
	in.ok("project", "check", "notes")

	tasks := []string{in.task("notes"), in.task("notes")}
	id := strings.TrimSpace(in.ok("batch", "add", "notes", "--name", "Two notes", "--tasks", strings.Join(tasks, ",")))

	run := in.cavu("", "batch", "run", id)
	require.Zero(t, run.code, run)

	show := in.ok("batch", "show", id)

	var marks []string
	for _, v := range values(show, "task:") {
		marks = append(marks, strings.Fields(v)[1])
	}

	assert.Equal(t, []string{"verified", "verified"}, marks, show)

	pulls := fake.Pulls()
	require.Len(t, pulls, 1, "one pull request for the batch")
	assert.True(t, pulls[0].Draft, "batch run alone marks nothing ready")
	assert.Equal(t, engine.BranchName("Two notes"), pulls[0].Head)

	heads := make([]string, len(tasks))

	for i, task := range tasks {
		exported := payloads[engine.ExportedPayload](t, shown(in.ok("task", "show", task, "--events")), "exported")
		require.Len(t, exported, 1)
		heads[i] = exported[0].HeadCommit
	}

	commits := strings.Fields(gitrepo.Git(t, bare, "log", "--format=%H", "main.."+pulls[0].Head))
	assert.Equal(t, []string{heads[1], heads[0]}, commits, "the branch holds both tasks' commits and nothing else")
}
