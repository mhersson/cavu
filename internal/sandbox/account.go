package sandbox

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/mhersson/cavu/internal/proc"
)

const (
	AccountHelper       = "account-helper"
	AccountMessageLimit = 1 << 20
)

var (
	// ErrAccountNotSent proves the helper could not have consumed a rotating token.
	ErrAccountNotSent = errors.New("sandbox: account helper did not start")
	errAccountHelper  = errors.New("sandbox: account helper failed, check the runtime and sandbox image")
)

// Account runs one trusted operation with no access to a project's files or
// environment. Neither a runtime diagnostic nor a partial reply is safe to log.
func (r Runtime) Account(ctx context.Context, image, instanceID string, request []byte) ([]byte, error) {
	if !instanceIDText.MatchString(instanceID) || checkArg("image", image) != nil || len(request) == 0 || len(request) > AccountMessageLimit {
		return nil, ErrAccountNotSent
	}

	if err := ctx.Err(); err != nil {
		return nil, errors.Join(ErrAccountNotSent, err)
	}

	return r.runAccount(ctx, accountSpec(image, instanceID), request)
}

func accountSpec(image, instanceID string) ContainerSpec {
	return ContainerSpec{
		Name:     namePrefix(instanceID) + "account-" + rand.Text(),
		Image:    image,
		Argv:     []string{"sleep", "90"},
		Labels:   map[string]string{instanceLabel: instanceID},
		Network:  "bridge",
		Hardened: true,
		MemoryMB: 256,
	}
}

func (r Runtime) runAccount(ctx context.Context, spec ContainerSpec, request []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	args, err := r.runArgs(spec, true)
	if err != nil {
		return nil, ErrAccountNotSent
	}

	// The main process expires and removes the container even if the host
	// dies. A failed cleanup must not discard a successfully rotated token.
	args = slices.Insert(args, 1, "--rm", "--log-driver=none", "--ulimit=core=0:0")

	defer func() {
		cleanup, finish := cleanupContext(ctx)
		defer finish()

		_ = r.Remove(cleanup, spec.Name)
	}()

	if err := r.run(ctx, call{args: args}); err != nil {
		return nil, errors.Join(ErrAccountNotSent, ctx.Err())
	}

	info, err := r.Inspect(ctx, spec.Name)
	if err != nil || !info.Running || info.Network != "bridge" || len(info.Mounts) != 0 {
		return nil, errors.Join(ErrAccountNotSent, ErrNotIsolated, ctx.Err())
	}

	env, err := r.output(ctx, "exec", spec.Name, "env", "-0")
	if err != nil || checkExecEnv(env) != nil {
		return nil, errors.Join(ErrAccountNotSent, ErrNotIsolated, ctx.Err())
	}

	// An exec's streams are private to the caller, outside container logs.
	reply := proc.NewBuffer(AccountMessageLimit)

	p, err := proc.Local{}.Start(ctx, proc.Command{
		Argv:   []string{r.Bin, "exec", "--interactive", spec.Name, "/usr/local/bin/cavu", AccountHelper},
		Env:    os.Environ(),
		Stdout: reply,
	})
	if err != nil {
		return nil, errors.Join(ErrAccountNotSent, ctx.Err())
	}

	// From here even a client crash leaves the outcome uncertain.
	go func() {
		_, _ = p.Stdin().Write(request)
		_ = p.Stdin().Close()
	}()

	code, err := proc.Wait(ctx, p)
	if err != nil || code != 0 || reply.Dropped() || len(reply.Bytes()) == 0 {
		return nil, errors.Join(errAccountHelper, ctx.Err())
	}

	return reply.Bytes(), nil
}
