package runner

import (
	"context"
	"errors"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/sandbox"
)

var (
	errFilter    = errors.New("CAVU cannot verify a checkout that uses Git filters such as Git LFS. Store the affected files directly in Git and remove their filter attributes")
	errSubmodule = errors.New("CAVU cannot verify a populated submodule. Leave submodules uninitialized during setup and work, or vendor the required files")
)

// Check the prepared tree against the same rules as the frozen commit.
// Only the latter needs its objects rehashed and the worktree restored.
var restoreFrozen = proc.SandboxOnly(gitFunc + `set -euo pipefail
[ -d .git/objects ] && [ ! -L .git ] || exit 1
head=$(g rev-parse --verify HEAD)
meta=$(mktemp -d /tmp/cavu-verify.XXXXXXXX)
trap 'rm -rf -- "$meta"' EXIT
g init -q --bare --template= "$meta"
export GIT_DIR="$meta" GIT_WORK_TREE=/workspace
if [ -n "$1" ]; then
  [ "$head" = "$1" ] || exit 1
  # Recompute IDs for the snapshot alone, independently of older history.
  src() { GIT_OBJECT_DIRECTORY=/workspace/.git/objects g "$@"; }
  src rev-list --objects --no-object-names --no-walk "$1" > "$meta/snapshot"
  src pack-objects --stdout --window=0 --compression=1 < "$meta/snapshot" | g index-pack --stdin
else
  export GIT_OBJECT_DIRECTORY=/workspace/.git/objects
fi
g read-tree "$head"
attrs=$(g ls-files -- ':(glob)**/.gitattributes')
if [ -n "$attrs" ]; then
  # check-attr emits NUL-terminated triples of path, name and value.
  g ls-files -z | g check-attr --cached -z --stdin filter |
    sed -zn '3~3{ /^unspecified$/d; /^unset$/d; p; }' > "$meta/filters"
  [ ! -s "$meta/filters" ] || exit 80
fi
# A gitlink records only a commit ID. Our clones leave those directories empty.
g ls-files --stage -z | sed -zn 's/^160000 [^\t]*\t//p' |
while IFS= read -r -d '' path; do
  [ ! -L "$path" ] || exit 81
  [ -e "$path" ] || continue
  [ -d "$path" ] || exit 81
  entry=$(find "./$path" -mindepth 1 -maxdepth 1 -printf x -quit)
  [ -z "$entry" ] || exit 81
done
[ -n "$1" ] || exit 0
g checkout-index --force --all
g clean -ffdq -e /.git/
extra=$(g ls-files --others --exclude-standard --directory)
[ -z "$extra" ]`)

func checkoutCommand(commit string) proc.Command {
	return proc.Command{
		Argv: []string{"bash", "-c", restoreFrozen, "bash", commit}, Dir: workspace,
		Env: []string{"PATH=/usr/bin:/bin", "HOME=/run/cavu", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0"},
	}
}

func checkCheckout(ctx context.Context, st *run, commit string) error {
	result, err := st.agent.Run(ctx, checkoutCommand(commit), gitTimeout)
	if err != nil {
		return err
	}

	if !result.TimedOut {
		switch result.ExitCode {
		case 0:
			return nil
		case 80:
			return errFilter
		case 81:
			return errSubmodule
		}
	}

	if commit == "" {
		return errors.New("cannot inspect the checkout for verification, check the setup command and its Git changes")
	}

	return errors.New("cannot restore the frozen checkout, inspect the workspace and its Git objects before retrying verification")
}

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
			if err := checkCheckout(ctx, st, c.Verify.Commit); err != nil {
				return engine.VerifyResult{}, err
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
