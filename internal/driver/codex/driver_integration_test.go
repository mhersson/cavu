//go:build integration

package codex_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/prompts"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/runner"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/mhersson/cavu/internal/testkit/mockresponses"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func attachments(t *testing.T) []engine.TaskImage {
	t.Helper()

	var p, j, g bytes.Buffer

	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	require.NoError(t, png.Encode(&p, img))
	require.NoError(t, jpeg.Encode(&j, img, nil))
	require.NoError(t, gif.Encode(&g, image.NewRGBA(image.Rect(0, 0, 3, 3)), nil))

	w, err := base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")
	require.NoError(t, err)

	return []engine.TaskImage{
		{Name: "one.png", Type: "image/png", Data: p.Bytes()},
		{Name: "two.jpg", Type: "image/jpeg", Data: j.Bytes()},
		{Name: "three.gif", Type: "image/gif", Data: g.Bytes()},
		{Name: "four.webp", Type: "image/webp", Data: w},
	}
}

func copyBase(t *testing.T, f *fixture, c sandbox.Container) {
	t.Helper()

	var b bytes.Buffer

	const p = "/tmp/base.bundle"
	require.NoError(t, c.CopyOut(t.Context(), p, &b))
	imp, err := f.sb.Importer(t.Context())
	require.NoError(t, err)
	require.NoError(t, imp.CopyIn(t.Context(), map[string][]byte{p: b.Bytes()}))
	out, err := imp.Run(t.Context(), proc.Command{Argv: []string{"git", "clone", "--bare", p, "/mirror"}, Dir: "/tmp"}, time.Minute)
	require.NoError(t, err)
	require.Zero(t, out.ExitCode, out.Output)
	require.NoError(t, f.sb.RemoveImporter(t.Context()))
	command(t, c, `blob=$(git rev-parse HEAD:AGENTS.override.md)
gitdir="$(git rev-parse --git-dir)/objects"
dir=$(printf %.2s "$blob")
mv "$gitdir/$dir/${blob#??}" /tmp/hidden-blob`)
}

func TestAdapterThroughRunner(t *testing.T) {
	const workModel = "gpt-6.3-astra"

	rt := sandboxtest.Runtime(t)
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt),
		mockresponses.Step{OmitContentType: true, Metadata: true, Commentary: "inspection-marker", ToolCall: object{
			"type": "custom_tool_call", "name": "exec", "call_id": "read",
			"input": `text(await tools.exec_command({cmd:'printf "read-%s" "$(cat value)" && echo 53 > value'}))`,
		}},
		mockresponses.Step{Text: `{"status":"blocked","questions":[{"question":"which value?","suggested_answer":"42"}]}`},
		mockresponses.Step{Command: `test "$(cat value)" = 17 && test "$TEST_TOOL_VALUE" = from-project && echo 42 > value`},
		mockresponses.Step{Text: `{"status":"done","title":"update","summary":"changed value","questions":[],"where_to_look":[],"assumptions":[]}`},
		mockresponses.Step{Text: `{"asked":{"pass":true,"reason":"meets"},"built":{"pass":true,"reason":"tested"},"findings":[]}`})
	image := sandboxtest.ResponsesImage(t, rt, claudecode.Version, claudecode.SHA512, api.Host)
	f := openFixtureForModel(t, rt, image, api, workModel)
	c := f.up(t, sandbox.PhaseAgent)
	command(t, c, `git init -q
git config user.name CAVU
git config user.email cavu@example.com
mkdir -p .agents/skills/base .codex
printf 'ignored-base-marker' > AGENTS.md
printf 'frozen-marker' > AGENTS.override.md
printf -- '---\nname: base\ndescription: base-description\n---\n#base' > .agents/skills/base/SKILL.md
echo 17 > value
echo 'test "$(cat value)" = 42' > test.sh
git add .
git commit -qm base
git bundle create /tmp/base.bundle HEAD
echo untrusted-marker > AGENTS.override.md
echo untrusted-marker > .agents/skills/base/SKILL.md
echo 'developer_instructions="untrusted-marker"' > .codex/config.toml
mkdir -p /home/agent/.codex
echo 'developer_instructions="untrusted-marker"' > /home/agent/.codex/config.toml`)
	out, err := c.Run(t.Context(), proc.Command{Dir: "/workspace", Argv: []string{"git", "rev-parse", "HEAD"}}, time.Minute)
	require.NoError(t, err)
	require.Zero(t, out.ExitCode)
	copyBase(t, f, c)
	require.NoError(t, f.sb.Down(t.Context()))
	cfg := f.config
	cfg.Repo.BaseCommit, cfg.Repo.Branch = strings.TrimSpace(out.Output), "cavu/task"
	cfg.Identity.Name, cfg.Identity.Email = "CAVU", "cavu@example.com"
	cfg.Harness, cfg.Connection = engine.HarnessCodex, "test-account"
	cfg.Agent.Model, cfg.Agent.Effort = workModel, "xhigh"
	cfg.Agent.Timeout, cfg.Agent.MaxTurns = 5*time.Minute, 4
	cfg.Agent.Instance.Instructions = "instance-marker"
	cfg.Agent.Instance.Skills = map[string]engine.File{"instance/SKILL.md": {Data: []byte("---\nname: instance\ndescription: instance-description\n---\n#instance")}}
	cfg.Setup.Env = map[string]string{"TEST_TOOL_VALUE": "from-project"}
	cfg.Task.Title = "task-marker"
	cfg.Task.Images = attachments(t)
	sid := engine.NewSessionID()
	cfg.Claim = engine.InferenceClaim{ID: "first", RunID: cfg.RunID, TaskID: cfg.TaskID, Connection: cfg.Connection, Model: workModel, Limit: 4}
	cfg.MessageID = engine.NewSessionID()
	cfg.Claim.SessionID, cfg.Claim.MessageID = sid, cfg.MessageID
	ref := engine.RunRef{InstanceID: cfg.InstanceID, Image: image, RunID: cfg.RunID, TaskID: cfg.TaskID, ProjectID: cfg.ProjectID}

	var (
		thread string
		bound  atomic.Bool
	)

	newRunner := func() *runner.Runner {
		r := runner.NewWithDrivers(rt, runner.Drivers{Codex: codex.New("0.1.0")}, nil)
		r.BindThread = func(_ context.Context, _ engine.InferenceClaim, prior, id string) error {
			assert.Empty(t, prior)
			assert.NotEmpty(t, id)
			assert.NotEqual(t, sid, id)
			assert.False(t, bound.Swap(true))

			thread = id

			return nil
		}
		r.OpenInference = func(context.Context, string, engine.InferenceClaim) (proxy.Authorize, error) {
			return func(context.Context, int) proxy.Authorization {
				assert.True(t, bound.Load())

				return proxy.Authorization{Token: "dummy"}
			}, nil
		}

		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			assert.NoError(t, r.Release(ctx, ref, engine.KeepVolumes))
		})

		return r
	}

	var versions []string

	progress := func(p engine.Progress) {
		if p.Type == engine.AgentStarted {
			versions = append(versions, p.Payload.(engine.AgentStartedPayload).Version)
		}
	}
	r := newRunner()
	read := engine.WorkRequest{Mode: engine.ModeReadiness, SessionID: sid}
	first, err := r.Work(t.Context(), cfg, read, progress)
	require.NoError(t, err)
	require.Equal(t, engine.OutcomeBlocked, first.Outcome, first.Detail)
	require.Equal(t, 2, first.Turns)
	require.Equal(t, []string{"42"}, first.SuggestedAnswers)
	require.NoError(t, r.Release(t.Context(), ref, engine.KeepVolumes))
	require.NotEmpty(t, thread)
	cfg.ThreadID, cfg.Recover, cfg.RecoverAdmitted, cfg.Claim.ID = thread, true, true, "recover"
	r = newRunner()
	recovered, err := r.Work(t.Context(), cfg, read, progress)
	require.NoError(t, err)
	require.Equal(t, engine.OutcomeBlocked, recovered.Outcome, recovered.Detail)
	require.Zero(t, recovered.Turns)
	require.Len(t, api.Requests(), 2)

	cfg.Recover, cfg.RecoverAdmitted, cfg.Claim.ID, cfg.MessageID = false, false, "answer", engine.NewSessionID()
	cfg.Claim.MessageID = cfg.MessageID
	work, err := r.Work(t.Context(), cfg, engine.WorkRequest{Mode: engine.ModeAnswer, Detail: "answer-marker", SessionID: sid, Resume: true}, progress)
	require.NoError(t, err)
	require.Equal(t, engine.OutcomeDone, work.Outcome, work.Detail)
	require.True(t, work.Changed)
	require.Equal(t, 2, work.Turns)
	require.Len(t, work.Usage, 1)
	require.EqualValues(t, 30, work.Usage[0].Input)
	require.NotEmpty(t, versions)
	assert.Equal(t, codex.Version, versions[0])

	cfg.Recover, cfg.RecoverAdmitted, cfg.Claim.ID = true, true, "recover-answer"
	second, err := r.Work(t.Context(), cfg, engine.WorkRequest{Mode: engine.ModeAnswer, Detail: "answer-marker", SessionID: sid, Resume: true}, progress)
	require.NoError(t, err)
	require.Equal(t, engine.OutcomeDone, second.Outcome, second.Detail)
	require.Zero(t, second.Turns)
	require.Equal(t, work.HeadCommit, second.HeadCommit)

	cfg.WithoutModel = true
	verified, err := r.Verify(t.Context(), cfg)
	require.NoError(t, err)
	require.Equal(t, engine.ResultPassed, verified.Result, verified.Output)

	reqs := api.Requests()
	require.Len(t, reqs, 4)

	var reasoning struct{ Effort string }
	require.NoError(t, json.Unmarshal(reqs[0].Body["reasoning"], &reasoning))
	assert.Equal(t, cfg.Agent.Effort, reasoning.Effort)
	assert.True(t, bytes.Contains(reqs[1].Body["input"], []byte("inspection-marker")))
	assert.True(t, bytes.Contains(reqs[1].Body["input"], []byte("read-17")))

	instructions, err := prompts.Render(prompts.Instructions, nil)
	require.NoError(t, err)

	for _, i := range []int{0, 2} {
		input := string(reqs[i].Body["input"])

		var messages []struct {
			Role    string
			Content []struct{ Text string }
		}
		require.NoError(t, json.Unmarshal(reqs[i].Body["input"], &messages))

		var workInstructions bool

		for _, m := range messages {
			for _, c := range m.Content {
				if m.Role == "developer" && strings.Contains(c.Text, strings.TrimSpace(instructions)) {
					workInstructions = true
				}
			}
		}

		assert.Equal(t, i == 2, workInstructions)

		for _, marker := range []string{"frozen-marker", "instance-marker", "base/SKILL.md", "instance/SKILL.md", "task-marker"} {
			assert.Contains(t, input, marker, "request %d lacks %s", i, marker)
		}

		for _, marker := range []string{"untrusted-marker", "ignored-base-marker"} {
			assert.NotContains(t, input, marker, "request %d includes %s", i, marker)
		}
		// Codex converts the 3x3 GIF to PNG and preserves the other formats.
		for _, mime := range []string{"jpeg", "webp"} {
			assert.Equal(t, 1, strings.Count(input, "data:image/"+mime+";base64,"), mime)
		}

		var widths []int

		for _, part := range strings.Split(input, "data:image/png;base64,")[1:] {
			raw, _, _ := strings.Cut(part, `"`)
			c, err := png.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(raw)))
			require.NoError(t, err)

			widths = append(widths, c.Width)
		}

		assert.Equal(t, []int{2, 3}, widths)
	}

	assert.Equal(t, 1, strings.Count(string(reqs[2].Body["input"]), "answer-marker"))
	require.NoError(t, r.Release(t.Context(), ref, engine.KeepVolumes))
	f.freshReviewer(t, thread, workModel)
}

func (f *fixture) freshReviewer(t *testing.T, worker, model string) {
	t.Helper()

	d := codex.New("test")
	grant := &proxy.Policy{ID: "review", Model: model, StandIn: proxy.NewStandIn(), Limit: 1, Deadline: time.Now().Add(time.Minute)}
	c, err := f.sb.Up(t.Context(), sandbox.PhaseReadOnly, sidecar.ProxyRequest{
		Guarded: true, Inference: grant, Authorize: func(context.Context, int) proxy.Authorization {
			return proxy.Authorization{Token: "dummy"}
		},
	}, nil)
	require.NoError(t, err)

	s := driver.Spec{
		Model: model, SessionID: engine.NewSessionID(), MessageID: engine.NewSessionID(), MaxTurns: 1,
		Dir: "/workspace", Home: "/home/agent", ConfigDir: d.ConfigDir("/home/agent"),
		Prompt: "review-marker", OutputSchema: prompts.ReviewSchema(), ReadOnly: true,
		Auth: driver.Auth{Mode: "subscription", BaseURL: sandbox.BridgeURL, Token: grant.StandIn},
		BindThread: func(_ context.Context, id string) error {
			assert.NotEqual(t, worker, id)

			return nil
		},
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	res, err := d.Run(ctx, c, s, func(driver.Event) {})
	require.NoError(t, err)
	require.Equal(t, driver.ReasonDone, res.Reason, res.Detail)

	requests := f.api.Requests()
	require.Len(t, requests, 5)
	input := string(requests[4].Body["input"])
	assert.Contains(t, input, "review-marker")
	assert.NotContains(t, input, "answer-marker")
	assert.NotContains(t, input, "task-marker")
}

func TestRejectLinkedSessionState(t *testing.T) {
	f := setup(t)
	c := f.up(t, sandbox.PhaseAgent)
	d := codex.New("test")
	s := driver.Spec{
		Model: model, SessionID: engine.NewSessionID(), MessageID: engine.NewSessionID(), MaxTurns: 1,
		Dir: "/workspace", Home: "/home/agent", ConfigDir: d.ConfigDir("/home/agent"),
		Prompt: "check", OutputSchema: prompts.ReadinessSchema(),
		Auth: driver.Auth{Mode: "subscription", BaseURL: sandbox.BridgeURL, Token: proxy.NewStandIn()},
		BindThread: func(context.Context, string) error {
			t.Fatal("unexpected binding")

			return nil
		},
	}

	for _, setup := range []string{
		`if [ -d .codex ]; then mv .codex prior; fi; mkdir -p elsewhere && echo safe >elsewhere/config.toml && ln -s elsewhere .codex && test -L .codex`,
		`unlink .codex && mkdir .codex && ln -s ../elsewhere .codex/sessions`,
		`unlink .codex/sessions && mkdir .codex/sessions && ln -s ../../elsewhere/config.toml .codex/sessions/test`,
	} {
		command(t, c, "cd /home/agent && "+setup)
		_, err := d.Run(t.Context(), c, s, func(driver.Event) {})
		require.Error(t, err)
		command(t, c, `test "$(cat /home/agent/elsewhere/config.toml)" = safe`)
	}

	require.Empty(t, f.api.Requests())
}

func TestAdapterCancelsReplacement(t *testing.T) {
	rt := sandboxtest.Runtime(t)
	held := make(chan struct{})
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt), mockresponses.Step{Command: "pwd", CachedTokens: 8}, mockresponses.Step{Hold: held})
	image := sandboxtest.ResponsesImage(t, rt, claudecode.Version, claudecode.SHA512, api.Host)
	f := openFixture(t, rt, image, api)
	cfg := f.config
	cfg.Harness, cfg.Connection = engine.HarnessCodex, "account"
	cfg.Agent.Model, cfg.Agent.Timeout, cfg.Agent.MaxTurns = model, 2*time.Minute, 2
	cfg.Task.Title = "original-marker"
	cfg.PriorAnswers = []string{"first-marker", "second-marker"}
	cfg.ThreadID, cfg.MessageID = engine.NewSessionID(), engine.NewSessionID()
	cfg.Claim = engine.InferenceClaim{
		ID: "replace", SessionID: engine.NewSessionID(), MessageID: cfg.MessageID, RunID: cfg.RunID, TaskID: cfg.TaskID, Connection: cfg.Connection, Model: model, Limit: 2,
	}
	r := runner.NewWithDrivers(rt, runner.Drivers{Codex: codex.New("test")}, nil)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		assert.NoError(t, r.Release(ctx, engine.RunRef{InstanceID: cfg.InstanceID, Image: image, RunID: cfg.RunID, TaskID: cfg.TaskID, ProjectID: cfg.ProjectID}, engine.KeepVolumes))
	})

	var (
		replaced    atomic.Bool
		replacement string
	)

	r.BindThread = func(_ context.Context, claim engine.InferenceClaim, prior, id string) error {
		assert.Equal(t, cfg.Claim, claim)
		assert.Equal(t, cfg.ThreadID, prior)
		assert.NotEqual(t, prior, id)
		assert.False(t, replaced.Swap(true))

		replacement = id

		return nil
	}
	r.OpenInference = func(context.Context, string, engine.InferenceClaim) (proxy.Authorize, error) {
		return func(_ context.Context, n int) proxy.Authorization {
			assert.True(t, replaced.Load())
			assert.Contains(t, []int{1, 2}, n)

			return proxy.Authorization{Token: "dummy"}
		}, nil
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	go func() {
		select {
		case <-held:
			cancel()
		case <-ctx.Done():
		}
	}()

	work, err := r.Work(ctx, cfg, engine.WorkRequest{Mode: engine.ModeAnswer, Resume: true, SessionID: cfg.Claim.SessionID, Detail: "second-marker"}, func(engine.Progress) {})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 2, work.Turns)
	require.Len(t, work.Usage, 1)
	require.True(t, work.CostMissing)
	require.EqualValues(t, 7, work.Usage[0].Input)
	require.EqualValues(t, 8, work.Usage[0].CacheRead)
	require.EqualValues(t, 5, work.Usage[0].Output)
	require.Empty(t, work.HeadCommit)

	reqs := api.Requests()
	require.Len(t, reqs, 2)

	for _, marker := range []string{"original-marker", "first-marker", "second-marker"} {
		assert.Equal(t, 1, strings.Count(string(reqs[0].Body["input"]), marker), marker)
	}

	cfg.ThreadID, cfg.Claim.ID = replacement, "recover"
	cfg.Recover, cfg.RecoverAdmitted, cfg.RecoverReplacement = true, true, true
	lookup, err := r.Work(t.Context(), cfg, engine.WorkRequest{Mode: engine.ModeAnswer, Resume: true, SessionID: cfg.Claim.SessionID, Detail: "second-marker"}, func(engine.Progress) {})
	require.NoError(t, err)
	require.Equal(t, engine.OutcomeTurnStopped, lookup.Outcome, lookup.Detail)
	require.Zero(t, lookup.Turns)
	require.False(t, lookup.CostMissing)
	require.Len(t, api.Requests(), 2)
}

func TestAdapterQuotaAndThrottling(t *testing.T) {
	rt := sandboxtest.Runtime(t)
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt),
		mockresponses.Step{Status: 429, ErrorCode: "rate_limit_exceeded"},
		mockresponses.Step{Status: 429, ErrorCode: "subscription_sharing_usage_limit_exceeded"},
		mockresponses.Step{ErrorCode: "subscription_sharing_usage_limit_exceeded"},
		mockresponses.Step{Text: `{"status":"blocked","questions":[{"question":"port?","suggested_answer":"42"}]}`})
	image := sandboxtest.ResponsesImage(t, rt, claudecode.Version, claudecode.SHA512, api.Host)
	cfg := openFixture(t, rt, image, api).config
	cfg.Harness, cfg.Connection = engine.HarnessCodex, "account"
	cfg.Agent.Model, cfg.Agent.Timeout, cfg.Agent.MaxTurns = model, time.Minute, 2
	cfg.Task.Title = "readiness-marker"
	cfg.Claim = engine.InferenceClaim{SessionID: engine.NewSessionID(), RunID: cfg.RunID, TaskID: cfg.TaskID, Connection: cfg.Connection, Model: model, Limit: 2}
	r := runner.NewWithDrivers(rt, runner.Drivers{Codex: codex.New("test")}, nil)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		assert.NoError(t, r.Release(ctx, engine.RunRef{InstanceID: cfg.InstanceID, Image: image, RunID: cfg.RunID, TaskID: cfg.TaskID, ProjectID: cfg.ProjectID}, engine.KeepVolumes))
	})

	var thread string

	r.BindThread = func(_ context.Context, _ engine.InferenceClaim, prior, id string) error {
		require.Empty(t, prior)
		require.Empty(t, thread)
		thread = id

		return nil
	}
	r.OpenInference = func(context.Context, string, engine.InferenceClaim) (proxy.Authorize, error) {
		return func(_ context.Context, n int) proxy.Authorization {
			assert.Equal(t, 1, n)

			return proxy.Authorization{Token: "dummy"}
		}, nil
	}

	for i, want := range []string{engine.OutcomeEndpointFailed, engine.OutcomeUsageLimit, engine.OutcomeUsageLimit, engine.OutcomeBlocked} {
		cfg.ThreadID = thread
		cfg.Claim.ID, cfg.MessageID = engine.NewSessionID(), engine.NewSessionID()
		cfg.Claim.MessageID = cfg.MessageID
		res, err := r.Work(t.Context(), cfg, engine.WorkRequest{Mode: engine.ModeReadiness, Resume: i > 0, SessionID: cfg.Claim.SessionID}, func(engine.Progress) {})
		require.NoError(t, err)
		require.Equal(t, want, res.Outcome, res.Detail)
		require.Len(t, api.Requests(), i+1)
		require.Equal(t, 1, res.Turns)
		require.NotEmpty(t, thread)

		if want != engine.OutcomeBlocked {
			require.Contains(t, res.Detail, "req_fixture")
			require.NotContains(t, res.Detail, "private-marker")
			require.Zero(t, res.ResetsAt)
		}
	}
}
