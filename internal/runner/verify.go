package runner

import (
	"context"
	"errors"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/sandbox"
)

// Rebuild tracked files without consulting the worker's index, filters or
// excludes. Keep dependencies ignored by the checked-out tree.
var restoreFrozen = proc.SandboxOnly(gitFunc + `set -eu
[ -d .git/objects ] && [ ! -L .git ] || exit 1
head=$(g rev-parse --verify HEAD)
[ "$head" = "$1" ] || exit 1
meta=$(mktemp -d /tmp/cavu-verify.XXXXXXXX)
trap 'rm -rf -- "$meta"' EXIT
g init -q --bare --template= "$meta"
export GIT_DIR="$meta" GIT_WORK_TREE=/workspace
# Recompute object IDs in a separate store. Only the frozen snapshot needs
# to be readable, regardless of the size or condition of older history.
src() { GIT_OBJECT_DIRECTORY=/workspace/.git/objects g "$@"; }
src rev-list --objects --no-object-names --no-walk "$1" > "$meta/snapshot"
src pack-objects --stdout --window=0 --compression=1 < "$meta/snapshot" | g index-pack --stdin
g read-tree "$1"
g checkout-index --force --all
g clean -fdq -e .git/
extra=$(g ls-files --others --exclude-standard --directory)
[ -z "$extra" ]`)

// Verify runs the verify command on the frozen work as a command of its own,
// in an agent container started afresh, so nothing the session left running
// survives to change what the gate sees.
func (r *Runner) Verify(ctx context.Context, c engine.RunConfig) (engine.VerifyResult, error) {
	if c.Verify.Waived {
		return engine.VerifyResult{Result: engine.ResultWaived}, nil
	}

	return act(ctx, r, c, sandbox.PhaseAgent, func(ctx context.Context, st *run, mask func(string) string) (engine.VerifyResult, error) {
		if err := st.restartAgent(ctx); err != nil {
			return engine.VerifyResult{}, err
		}

		if c.Verify.Commit != "" {
			check := proc.Command{
				Argv: scriptArgv(restoreFrozen, c.Verify.Commit), Dir: workspace,
				Env: []string{"PATH=/usr/bin:/bin", "HOME=/run/cavu", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0"},
			}

			result, err := st.agent.Run(ctx, check, gitTimeout)
			if err != nil {
				return engine.VerifyResult{}, err
			}

			if result.ExitCode != 0 || result.TimedOut {
				return engine.VerifyResult{}, errors.New("cannot restore the frozen checkout, inspect the workspace and its Git objects before retrying verification")
			}
		}

		res, err := runVerify(ctx, st, c)
		res.Output = proc.HeadTail(mask(res.Output), proc.CaptureCap)

		return res, err
	})
}

// restartAgent replaces the agent container the action found up with a fresh
// one on the same volumes, so nothing a session or an earlier command left
// running survives; one the action started is fresh already. Its caller's act
// brought the agent phase up, and Restart restarts the phase of the last Up,
// so the read-only phase is never restarted to write.
func (st *run) restartAgent(ctx context.Context) error {
	if !st.kept {
		return nil
	}

	return st.replaceAgent(ctx)
}

func (st *run) replaceAgent(ctx context.Context) error {
	st.agent = nil

	a, err := st.sb.Restart(ctx)
	if err != nil {
		return err
	}

	st.agent = a

	return nil
}
