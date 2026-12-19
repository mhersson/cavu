//go:build integration

package runner

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
)

// A verify command that runs past its timeout is stopped inside the container
// and gives timeout.
func TestVerifyTimeout(t *testing.T) {
	r, c, _ := fixtureRun(t, map[string]string{"notes.txt": "first line\n"})
	c.Verify.Waived = true

	res, err := r.Prepare(t.Context(), c)
	require.NoError(t, err)
	require.Empty(t, res.FailedStep, res.Output)

	c.Repo.BaseCommit, c.Ecosystems = res.BaseCommit, res.Ecosystems
	c.Verify.Waived, c.Verify.Command, c.Verify.Timeout = false, "sleep 300", 2*time.Second

	started := time.Now()
	vr, err := r.Verify(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, engine.ResultTimeout, vr.Result, vr.Output)
	assert.Less(t, time.Since(started), time.Minute)

	left := runIn(t, r.state(c.RunID), "pgrep", "-f", "^sleep 300$")
	assert.Equal(t, 1, left.ExitCode, "a sleep process remains: %s", left.Output)
}

func TestVerificationProcessCannotReachNextGrant(t *testing.T) {
	r, c, _ := fixtureRun(t, map[string]string{"notes.txt": "initial\n"})
	setup := codexConfig()
	c.Harness, c.Connection, c.Agent, c.Claim = setup.Harness, setup.Connection, setup.Agent, setup.Claim
	c.Claim.TaskID, c.Claim.RunID = c.TaskID, c.RunID
	c.MessageID = c.Claim.MessageID
	c.Verify.Waived = true
	done := driver.Result{Reason: driver.ReasonDone, Structured: structured(map[string]any{"status": "done", "title": "notes", "summary": "changed notes"})}
	d := &fakeAgent{results: []driver.Result{done, done}}
	r.drivers.Codex = otherAgent{d}
	r.OpenInference = fakeInference
	prepared, err := r.Prepare(t.Context(), c)
	require.NoError(t, err)
	require.Empty(t, prepared.FailedStep, prepared.Output)
	c.Repo.BaseCommit, c.Ecosystems = prepared.BaseCommit, prepared.Ecosystems
	st := r.state(c.RunID)
	d.during = func(context.Context, func(driver.Event)) {
		require.Equal(t, 1, runIn(t, st, "pgrep", "-f", "^sleep 293$").ExitCode)
		require.Zero(t, runIn(t, st, "sh", "-c", "echo changed >> notes.txt").ExitCode)
	}
	work, err := r.Work(t.Context(), c, startWork, noProgress)
	require.NoError(t, err)
	require.Equal(t, engine.OutcomeDone, work.Outcome, work.Detail)

	verify := c
	verify.WithoutModel, verify.Verify.Waived = true, false
	verify.Verify.Timeout, verify.Verify.Command = time.Minute, "setsid sleep 293 </dev/null >/dev/null 2>&1 &"
	vr, err := r.Verify(t.Context(), verify)
	require.NoError(t, err)
	require.Equal(t, engine.ResultPassed, vr.Result, vr.Output)
	require.Zero(t, runIn(t, st, "pgrep", "-f", "^sleep 293$").ExitCode)

	c.Claim.ID = "second"
	work, err = r.Work(t.Context(), c, startWork, noProgress)
	require.NoError(t, err)
	require.Equal(t, engine.OutcomeDone, work.Outcome, work.Detail)
}

func TestVerifyChecksFrozenHeadAfterRestart(t *testing.T) {
	r, c, _ := fixtureRun(t, map[string]string{"notes.txt": "initial\n"})
	c.Verify.Waived = true
	prepared, err := r.Prepare(t.Context(), c)
	require.NoError(t, err)
	require.Empty(t, prepared.FailedStep, prepared.Output)
	c.Repo.BaseCommit, c.Ecosystems = prepared.BaseCommit, prepared.Ecosystems
	c.Verify.Commit, c.Verify.Waived, c.WithoutModel = prepared.BaseCommit, false, true

	c.Verify.Command, c.Verify.Timeout = `test "$(cat notes.txt)" = initial && test ! -e coverage.out && test ! -e hidden && touch /home/agent/verified`, time.Minute

	for _, flag := range []string{"--assume-unchanged", "--skip-worktree"} {
		dirty := `git update-index "$1" notes.txt && echo change > notes.txt &&
echo hidden >> .git/info/exclude && touch hidden coverage.out`
		require.Zero(t, runIn(t, r.state(c.RunID), "sh", "-ec", dirty, "sh", flag).ExitCode)
		res, err := r.Verify(t.Context(), c)
		require.NoError(t, err)
		require.Equal(t, engine.ResultPassed, res.Result, res.Output)
	}

	require.Zero(t, runIn(t, r.state(c.RunID), "git", "-c", "user.name=CAVU", "-c", "user.email=cavu@example.com", "commit", "--allow-empty", "-qm", "other").ExitCode)
	_, err = r.Verify(t.Context(), c)
	require.Error(t, err)
}
