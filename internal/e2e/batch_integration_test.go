//go:build integration

package e2e

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/engine"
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
	ID          int64
	Version     int64
	Status      string
	Verified    int
	Marks       []string
	Complete    bool
	StopReason  string `json:"stop_reason"`
	Branch      string
	PullRequest *struct {
		Number       int
		Branch, Head string
		State        string
	} `json:"pull_request"`
}

func TestBatchOfTwoIntoOnePullRequest(t *testing.T) {
	t.Parallel()

	mock := mockapi.Start(t, []mockapi.Step{addFile("one"), done, addFile("two"), done})
	in := setup(t, mock.HostURL())
	fake, bare := in.forge()
	s := in.serve()

	defer s.stop()

	// The setup fails anywhere but at the base commit, and the verify passes the
	// second task's file only beside the first's.
	s.projectOf(map[string]any{
		"name": "notes", "setup_command": `test "$(git rev-parse HEAD)" = "$CAVU_BASE_COMMIT" && test ! -e one.txt`,
		"verify_command": verify + " && { test ! -e two.txt || test -e one.txt; }",
		"switches":       map[string]bool{"readiness": false, "review": false, "verify_fix": false},
	})

	var one, two apiTask

	s.call(http.MethodPost, "/api/tasks", map[string]any{"project": "notes", "title": "Add one"}, http.StatusCreated, &one)
	s.call(http.MethodPost, "/api/tasks", map[string]any{"project": "notes", "title": "Add two"}, http.StatusCreated, &two)

	var b apiBatch

	s.call(http.MethodPost, "/api/batches", map[string]any{"project": "notes", "name": "Two notes", "tasks": []int64{one.ID, two.ID}}, http.StatusCreated, &b)
	s.call(http.MethodPost, fmt.Sprintf("/api/batches/%d/actions", b.ID), map[string]any{"action": "start", "version": b.Version}, http.StatusOK, &b)
	require.Equal(t, "running", b.Status)

	// A task is in review from its export, before its publish, so the batch is
	// what is waited on: complete once the second's publish ended its run.
	id := b.ID

	within(t, 2*patience, func() (bool, string) {
		b = apiBatch{}
		body := s.call(http.MethodGet, fmt.Sprintf("/api/batches/%d", id), nil, http.StatusOK, &b)

		return b.Complete || b.Status == "blocked", body
	})
	require.True(t, b.Complete, "the batch stopped at %v: %s", b.Marks, b.StopReason)
	require.NotNil(t, b.PullRequest)

	first, second := s.events(one.ID), s.events(two.ID)
	exported := payloads[engine.ExportedPayload](t, first, "exported")
	require.Len(t, exported, 1, eventLines(first))

	assert.Greater(t, idOf(t, second, "task_started"), idOf(t, first, "run_ended"), "the second task starts once the first is verified")
	assert.Equal(t, []engine.RunStartedPayload{{Reason: "initial", Start: exported[0].HeadCommit}},
		payloads[engine.RunStartedPayload](t, second, "run_started"), "the second task starts from the first's commit")

	base := tip(t, bare, "main")
	for _, events := range [][]apiEvent{first, second} {
		prepared := payloads[engine.PreparedPayload](t, events, "prepared")
		require.Len(t, prepared, 1, eventLines(events))
		assert.Equal(t, base, prepared[0].BaseCommit, "each task sets up at the batch's base commit")
	}

	assert.Equal(t, []string{"verified", "verified"}, b.Marks)
	assert.Equal(t, engine.BranchName("Two notes"), b.Branch)

	pulls := fake.Pulls()
	require.Len(t, pulls, 1, "one pull request for the batch")
	assert.Equal(t, []forgefake.Pull{{
		Number: b.PullRequest.Number, NodeID: pulls[0].NodeID, Title: "Two notes", Body: pulls[0].Body,
		Base: "main", Head: b.Branch, Draft: true, State: "open",
	}}, pulls)

	last := payloads[engine.ExportedPayload](t, second, "exported")
	require.Len(t, last, 1, eventLines(second))

	commits := strings.Fields(gitrepo.Git(t, bare, "log", "--format=%H", "main.."+b.Branch))
	require.Len(t, commits, 2, "the branch holds both tasks' commits and nothing else")
	assert.Equal(t, exported[0].HeadCommit, commits[1])
	assert.Equal(t, last[0].HeadCommit, commits[0])
	assert.Equal(t, b.PullRequest.Head, commits[0])
}
