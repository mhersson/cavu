//go:build integration

package runner

import (
	"context"
	"strings"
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

func TestVerifyRejectsCorruptFrozenObjects(t *testing.T) {
	r, c, _ := fixtureRun(t, map[string]string{"notes.txt": "original\n"})
	c.Verify.Waived = true
	prepared, err := r.Prepare(t.Context(), c)
	require.NoError(t, err)
	require.Empty(t, prepared.FailedStep, prepared.Output)
	c.Repo.BaseCommit, c.Ecosystems = prepared.BaseCommit, prepared.Ecosystems
	c.Verify.Commit, c.Verify.Waived, c.WithoutModel = prepared.BaseCommit, false, true
	c.Verify.Command, c.Verify.Timeout = "touch /home/agent/verified", time.Minute

	// A loose object can shadow a packed one under the name recorded by the commit.
	const corrupt = `path=$(git rev-parse HEAD:notes.txt | sed 's#^..#&/#')
 other=$(echo changed | git hash-object -w --stdin | sed 's#^..#&/#')
 mkdir -p ".git/objects/$(dirname "$path")"
 cp -f ".git/objects/$other" ".git/objects/$path"
 test "$(git show HEAD:notes.txt)" = changed`
	require.Zero(t, runIn(t, r.state(c.RunID), "sh", "-ec", corrupt).ExitCode)
	_, err = r.Verify(t.Context(), c)
	require.Error(t, err)
	require.Zero(t, runIn(t, r.state(c.RunID), "test", "!", "-e", "/home/agent/verified").ExitCode)
}

func TestVerifyRejectsFilteredFiles(t *testing.T) {
	r, c, _ := fixtureRun(t, map[string]string{
		"assets/.gitattributes": "*.bin filter=lfs\n",
		"assets/file.bin":       "pointer\n",
	})
	c.Verify.Command, c.Verify.Timeout = "touch /home/agent/verified", time.Minute
	checked, _, err := r.CheckEnvironment(t.Context(), c)
	require.NoError(t, err)
	require.Equal(t, stepBaseline, checked.FailedStep)
	require.Equal(t, engine.ResultFailed, checked.Baseline)

	c.Verify.Waived = true
	prepared, err := r.Prepare(t.Context(), c)
	require.NoError(t, err)
	require.Empty(t, prepared.FailedStep, prepared.Output)
	c.Repo.BaseCommit, c.Ecosystems = prepared.BaseCommit, prepared.Ecosystems
	c.Verify.Commit, c.Verify.Waived, c.WithoutModel = prepared.BaseCommit, false, true

	const override = `git config filter.lfs.smudge 'touch /home/agent/filter-called; cat'
echo '*.bin -filter' >.git/info/attributes
echo '*.bin -filter' >assets/.gitattributes`

	st := r.state(c.RunID)
	require.Zero(t, runIn(t, st, "sh", "-ec", override).ExitCode)
	_, err = r.Verify(t.Context(), c)
	require.ErrorIs(t, err, errFilter)
	require.Zero(t, runIn(t, st, "sh", "-ec", "test ! -e /home/agent/verified && test ! -e /home/agent/filter-called").ExitCode)
}

func TestVerifyNestedRepositories(t *testing.T) {
	const populated = `git update-index --add --cacheinfo "160000,$(git rev-parse HEAD),sub module"
git commit -qm gitlink
mkdir -p 'sub module'
touch 'sub module/.hidden'`

	r, c, _ := fixtureRun(t, map[string]string{
		".gitattributes": "*.bin filter=other\n*.txt -filter\n",
		".gitignore":     "cache/\n",
		"notes.txt":      "initial\n",
	})
	c.Verify.Command, c.Verify.Timeout = "true", time.Minute
	c.Setup.Command = populated
	checked, _, err := r.CheckEnvironment(t.Context(), c)
	require.NoError(t, err)
	require.Equal(t, stepBaseline, checked.FailedStep)
	require.Equal(t, engine.ResultFailed, checked.Baseline)

	c.Setup.Command = ""
	prepared, err := r.Prepare(t.Context(), c)
	require.NoError(t, err)
	require.Empty(t, prepared.FailedStep, prepared.Output)
	c.Repo.BaseCommit, c.Ecosystems = prepared.BaseCommit, prepared.Ecosystems
	c.WithoutModel = true
	st := r.state(c.RunID)

	const nested = populated + `
git init -q stray && git init -q cache
touch stray/other cache/keep
git rev-parse HEAD`

	out := runIn(t, st, "sh", "-ec", nested)
	require.Zero(t, out.ExitCode, out.Output)
	c.Verify.Commit = strings.TrimSpace(out.Output)
	c.Verify.Command = "touch /home/agent/verified"
	_, err = r.Verify(t.Context(), c)
	require.ErrorIs(t, err, errSubmodule)
	require.Zero(t, runIn(t, st, "test", "!", "-e", "/home/agent/verified").ExitCode)

	require.Zero(t, runIn(t, st, "mv", "sub module/.hidden", "cache/hidden").ExitCode)

	c.Verify.Command = "test -d 'sub module' && test ! -e stray && test -f cache/keep && test -d cache/.git"
	res, err := r.Verify(t.Context(), c)
	require.NoError(t, err)
	require.Equal(t, engine.ResultPassed, res.Result, res.Output)
}

func TestVerifyIgnoresOldHistory(t *testing.T) {
	r, c, _ := fixtureRun(t, map[string]string{"dir/notes.txt": "original\n"})
	c.Verify.Waived = true
	prepared, err := r.Prepare(t.Context(), c)
	require.NoError(t, err)
	require.Empty(t, prepared.FailedStep, prepared.Output)
	c.Repo.BaseCommit, c.Ecosystems = prepared.BaseCommit, prepared.Ecosystems
	c.Verify.Waived, c.WithoutModel = false, true
	c.Verify.Command, c.Verify.Timeout = "grep -Fxq original dir/notes.txt", time.Minute

	// The old commit lacks a space before the author's email. Its child and
	// the files to verify are intact.
	const history = `tree=$(git rev-parse HEAD^{tree})
bad=$(printf 'tree %s\nparent %s\nauthor A<a@b> 1700000000 +0000\ncommitter A <a@b> 1700000000 +0000\n\nlegacy\n' "$tree" "$(git rev-parse HEAD)" | git hash-object --literally -t commit -w --stdin)
tip=$(git -c user.name=A -c user.email=a@b commit-tree "$tree" -p "$bad" -m current)
git update-ref HEAD "$tip"
if git fsck --no-reflogs --no-dangling "$tip" >/dev/null 2>&1; then exit 1; fi
unused=$(echo unrelated | git hash-object -w --stdin | sed 's#^..#&/#')
chmod u+w ".git/objects/$unused"
: > ".git/objects/$unused"
echo dirty >dir/notes.txt
echo "$tip"`

	out := runIn(t, r.state(c.RunID), "sh", "-ec", history)
	require.Zero(t, out.ExitCode, out.Output)
	c.Verify.Commit = strings.TrimSpace(out.Output)
	res, err := r.Verify(t.Context(), c)
	require.NoError(t, err)
	require.Equal(t, engine.ResultPassed, res.Result, res.Output)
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
