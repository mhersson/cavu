//go:build integration

package runner

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/replay"
	"github.com/mhersson/cavu/internal/store"
	"github.com/mhersson/cavu/internal/testkit/gitrepo"
	"github.com/mhersson/cavu/internal/testkit/mockapi"
	"github.com/mhersson/cavu/internal/testkit/mockresponses"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
)

type replayCase struct {
	title, body, command string
	image                bool
	stop, marker         string
	additions            []string
	findings             int
}

// Identical scripted calls and answers isolate the behavior of the pinned binaries.
func TestReplayAcrossHarnesses(t *testing.T) {
	const (
		tail    = "CAVU-REPLAY-TAIL"
		picture = "/run/cavu/images/1-size.png"
	)

	png := pngImage(t)
	cases := []replayCase{
		{title: "Add a second line", command: "echo second >> notes.txt", additions: []string{"+++ b/notes.txt", "+second"}},
		{
			title: "Index the notes", command: "echo indexed >> notes.txt && echo notes.txt > index.txt", findings: 1,
			additions: []string{"+++ b/index.txt", "+notes.txt", "+++ b/notes.txt", "+indexed"},
		},
		{title: "Change the notes", stop: engine.StopQuestion},
		{title: "Replace the required line", command: "echo broken > notes.txt", stop: engine.StopVerifyFailed},
		{
			title: "Record the picture size", image: true, marker: picture,
			command:   fmt.Sprintf("echo '%x  %s' | sha256sum -c - && echo 2x2 >> notes.txt", sha256.Sum256(png), picture),
			additions: []string{"+++ b/notes.txt", "+2x2"},
		},
		{
			title: "Record the final marker", marker: tail, body: strings.Repeat("Earlier notes.\n", 4096) + tail,
			command: "echo " + tail + " >> notes.txt", additions: []string{"+++ b/notes.txt", "+" + tail},
		},
	}

	ctx := t.Context()
	key, token := "key-"+randomInstance(t), "token-"+randomInstance(t)
	messages, responses, markers := replayScripts(cases, token)
	rt := sandboxtest.Runtime(t)
	claude := mockapi.Start(t, messages)
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt), responses...)
	ca, _, _ := sandboxtest.CA(t)
	image := sandboxtest.ResponsesImageWithCA(t, rt, claudecode.Version, claudecode.SHA512, api.Host, ca)
	px := openPublishFixture(t, engine.ForgeAccess{Token: publishToken}, image)
	loop, s := pipelineLoop(t, px, token)
	require.NoError(t, loop.ChangeSettings(ctx, map[string]string{
		"harness": engine.HarnessClaudeCode, "endpoint_mode": "key", "model_work": "claude-haiku-5-5",
		"endpoint_url": claude.HostURL(), "endpoint_auth_header": "bearer",
	}, map[string]string{engine.SecretEndpointCredential: key}, nil))

	project, err := engine.AddProject(ctx, s, store.Project{
		Name: "notes", RepoURL: px.c.Repo.URL, BaseBranch: "main",
		VerifyCommand: "grep -Fxq 'first line' notes.txt",
		Switches:      map[string]bool{"readiness": false, "verify_fix": false},
	})
	require.NoError(t, err)
	base, _, err := loop.CheckProject(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, engine.ResultPassed, base.Baseline, base.Output)

	for _, tc := range cases {
		task, err := s.CreateTask(ctx, store.Task{ProjectID: project.ID, Title: tc.title, Body: tc.body, BaseCommit: base.BaseCommit})
		require.NoError(t, err)

		if tc.image {
			_, err = engine.AddImage(ctx, s, store.Image{TaskID: task.ID, Name: "size.png", Type: "image/png"}, bytes.NewReader(png))
			require.NoError(t, err)
		}

		require.NoError(t, replay.Mark(ctx, s, task.ID, true))
	}

	before, err := s.Settings(ctx)
	require.NoError(t, err)

	run := func(cfg replay.Config, version string) []store.ReplayItem {
		r, err := replay.Run(ctx, s, loop, cfg, loop.RunTask, io.Discard)
		require.NoError(t, err)
		items, err := s.ReplayItems(ctx, r.ID)
		require.NoError(t, err)
		require.Len(t, items, len(cases))

		switches := engine.ProjectSwitches(project)
		switches["publish"] = false

		for i, item := range items {
			assert.Equal(t, base.BaseCommit, item.Inputs.BaseCommit)
			assert.Equal(t, image, item.Image)
			assert.Equal(t, cmp.Or(cfg.Harness, before["harness"]), item.Harness)
			assert.Equal(t, []string{version}, item.Versions)
			assert.Equal(t, cmp.Or(cfg.Model, before["model_work"]), item.Model)
			assert.Equal(t, item.Model, item.ReviewModel)
			assert.Equal(t, item.Model, item.StrongModel)
			assert.Equal(t, switches, item.Switches)
			checkReplayItem(t, item, cases[i])
		}

		assert.Empty(t, px.fake.Pulls())
		assert.Equal(t, base.BaseCommit+" refs/heads/main", gitrepo.Git(t, px.bare, "for-each-ref", "--format=%(objectname) %(refname)"))

		return items
	}

	baseline := run(replay.Config{Name: "claude-baseline"}, claudecode.Version)

	assert.Empty(t, api.Requests())

	var calls [][]byte

	claudeRequests := claude.Requests()
	for _, req := range claudeRequests {
		assert.True(t, slices.Equal(req.Header.Values("Authorization"), []string{"Bearer " + key}))
		assert.False(t, bytes.Contains(req.Body, []byte(token)))

		if req.ModelCall {
			calls = append(calls, req.Body)
		}
	}

	require.Len(t, calls, len(messages))

	candidate := run(replay.Config{Name: "codex-candidate", Harness: engine.HarnessCodex, Model: "gpt-6.2-sol"}, codex.Version)

	assert.Len(t, claude.Requests(), len(claudeRequests))

	after, err := s.Settings(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after)

	requests := api.Requests()
	require.Len(t, requests, len(responses))

	for i, req := range requests {
		assert.True(t, req.Admitted)
		body, err := json.Marshal(req.Body)
		require.NoError(t, err)
		assert.False(t, bytes.Contains(body, []byte(key)))

		if marker := markers[i]; marker != "" {
			assert.True(t, bytes.Contains(calls[i], []byte(marker)), "Claude request %d", i)
			assert.True(t, bytes.Contains(body, []byte(marker)), "Codex request %d", i)

			if marker == picture {
				assert.True(t, bytes.Contains(body, []byte("iVBORw0KGgo")))
			}
		}
	}

	for i, item := range candidate {
		prev := baseline[i]
		assert.Equal(t, prev.SourceTaskID, item.SourceTaskID)
		assert.Equal(t, "key", prev.Mode)
		assert.Equal(t, "subscription", item.Mode)
		assert.Positive(t, item.CostMissingSessions)
		assert.Equal(t, prev.Inputs, item.Inputs)

		if item.DiffPath != "" {
			assert.NotEqual(t, prev.DiffPath, item.DiffPath)
			left, err := os.ReadFile(prev.DiffPath)
			require.NoError(t, err)
			right, err := os.ReadFile(item.DiffPath)
			require.NoError(t, err)
			assert.Equal(t, left, right)
		}
	}
}

func replayScripts(cases []replayCase, token string) ([]mockapi.Step, []mockresponses.Step, map[int]string) {
	var (
		messages  []mockapi.Step
		responses []mockresponses.Step
	)

	markers := map[int]string{}

	answer := func(body string) {
		messages = append(messages, mockapi.Step{Tool: mockapi.Structured, Input: json.RawMessage(body)})
		responses = append(responses, mockresponses.Step{Credential: token, Text: body})
	}

	for _, tc := range cases {
		if tc.stop == engine.StopQuestion {
			answer(`{"status":"blocked","title":"","summary":"","questions":["Which line?"],"where_to_look":[],"assumptions":[]}`)

			continue
		}

		// Later calls can contain the marker from the tool's command.
		markers[len(messages)] = tc.marker
		messages = append(messages, bash(tc.command))
		responses = append(responses, mockresponses.Step{Credential: token, Command: tc.command})

		answer(`{"status":"done","title":"Notes","summary":"Edited notes","questions":[],"where_to_look":[],"assumptions":[]}`)

		if tc.stop == "" {
			findings := "[]"
			if tc.findings > 0 {
				findings = `[{"severity":"minor","where":"index.txt","what":"Missing heading","why":"Clarity"}]`
			}

			answer(`{"asked":{"pass":true,"reason":"Complete"},"built":{"pass":true,"reason":"Checked"},"findings":` + findings + `}`)
		}
	}

	return messages, responses, markers
}

func checkReplayItem(t *testing.T, item store.ReplayItem, tc replayCase) {
	t.Helper()

	t.Logf("%s %s verify=%q stop=%q unanswered=%d findings=%d active=%s tokens=%d",
		item.Harness, tc.title, item.Verify, item.Stop, item.Unanswered, item.Findings, item.Active, item.Tokens)
	require.Equal(t, tc.stop, item.Stop, tc.title)
	assert.Positive(t, item.Tokens)
	assert.Positive(t, item.Active)
	assert.LessOrEqual(t, item.Active, item.Duration)
	assert.Equal(t, tc.title, item.Inputs.Title)
	assert.Equal(t, tc.body, item.Inputs.Body)
	assert.Equal(t, tc.image, strings.Contains(item.Inputs.Images, "size.png"))
	assert.Equal(t, tc.findings, item.Findings)
	assert.Equal(t, item.Asked, item.Unanswered)

	switch tc.stop {
	case engine.StopQuestion:
		assert.Equal(t, 1, item.Unanswered)
		assert.Empty(t, item.Verify)
		assert.Empty(t, item.DiffPath)
	case engine.StopVerifyFailed:
		assert.Equal(t, engine.ResultFailed, item.Verify)
		assert.Empty(t, item.DiffPath)
	default:
		require.Equal(t, engine.ResultPassed, item.Verify)
		assert.Equal(t, engine.ReviewReviewed, item.Review)

		diff, err := os.ReadFile(item.DiffPath)
		require.NoError(t, err)

		var additions []string

		for line := range strings.SplitSeq(string(diff), "\n") {
			if strings.HasPrefix(line, "+") {
				additions = append(additions, line)
			}
		}

		require.Equal(t, tc.additions, additions)
		t.Logf("%s", diff)
	}
}
