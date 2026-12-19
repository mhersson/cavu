package sandbox

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fakeAccount(t *testing.T, kind string) (Runtime, *fake, ContainerSpec) {
	t.Helper()

	r, f := fakeRuntime(t, kind)
	spec := accountSpec("cavu-sandbox:test", instanceA)
	f.set(t, "out."+spec.Name, fakeContainer{network: "bridge"}.inspect(t))
	f.set(t, "out.-0", []byte(cleanEnv))
	f.set(t, "out."+AccountHelper, []byte("private-reply"))

	return r, f, spec
}

func TestAccountUsesPrivateExec(t *testing.T) {
	for _, kind := range []string{"docker", "podman"} {
		t.Run(kind, func(t *testing.T) {
			r, f, spec := fakeAccount(t, kind)
			got, err := r.runAccount(t.Context(), spec, []byte(secret))
			require.NoError(t, err)
			assert.Equal(t, "private-reply", string(got))

			calls := f.calls(t)
			require.Len(t, calls, 5)

			assert.True(t, strings.HasPrefix(spec.Name, namePrefix(instanceA)))
			assert.NotEqual(t, spec.Name, accountSpec(spec.Image, instanceA).Name)

			start := calls[0].argv
			assert.Subset(t, start, []string{
				"--label=cavu.instance=" + instanceA, "--network=bridge", "--pull=never", "--rm",
				"--cap-drop=ALL", "--security-opt=no-new-privileges", "--user=1000:1000",
				"--ulimit=core=0:0", "--log-driver=none", "--memory=256m",
			})
			assert.NotContains(t, strings.Join(start, " "), "--mount")
			assert.NotContains(t, strings.Join(start, " "), "cavu.project")
			assert.Equal(t, []string{"exec", "--interactive", spec.Name, "/usr/local/bin/cavu", AccountHelper}, calls[3].argv)
			assert.Equal(t, []string{"rm", "--force", spec.Name}, calls[4].argv)

			for i, call := range calls {
				assert.NotContains(t, strings.Join(call.argv, " "), secret)
				assert.Empty(t, call.fd3)

				if i == 3 {
					assert.Equal(t, secret, string(call.stdin))
				} else {
					assert.Empty(t, call.stdin)
				}
			}
		})
	}
}

func TestAccountRejectsUntrustedContainerBeforeSending(t *testing.T) {
	for _, test := range []struct {
		name      string
		container fakeContainer
		env       string
	}{
		{"bind", fakeContainer{network: "bridge", mounts: []MountInfo{{Type: "bind", Source: "/home", Target: "/home"}}}, cleanEnv},
		{"volume", fakeContainer{network: "bridge", mounts: []MountInfo{{Type: "volume", Source: "cache", Target: "/cache"}}}, cleanEnv},
		{"host network", fakeContainer{network: "host"}, cleanEnv},
		{"proxy", fakeContainer{network: "bridge"}, "HTTPS_PROXY=" + secret + "\x00"},
		{"inherited environment", fakeContainer{network: "bridge"}, "PROJECT=" + secret + "\x00"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, f, spec := fakeAccount(t, "docker")
			f.set(t, "out."+spec.Name, test.container.inspect(t))
			f.set(t, "out.-0", []byte(test.env))

			got, err := r.runAccount(t.Context(), spec, []byte(secret))
			require.ErrorIs(t, err, ErrNotIsolated)
			require.ErrorIs(t, err, ErrAccountNotSent)
			assert.NotContains(t, err.Error(), secret)
			assert.Empty(t, got)

			calls := f.calls(t)
			assert.Equal(t, "rm", calls[len(calls)-1].argv[0])

			for _, call := range calls {
				assert.Empty(t, call.stdin)
			}
		})
	}
}

func TestAccountBoundsAndFailures(t *testing.T) {
	r, f, spec := fakeAccount(t, "docker")
	_, err := r.Account(t.Context(), spec.Image, instanceA, make([]byte, AccountMessageLimit+1))
	require.ErrorIs(t, err, ErrAccountNotSent)

	_, err = r.Account(t.Context(), spec.Image, "", []byte(secret))
	require.ErrorIs(t, err, ErrAccountNotSent)

	canceled, stop := context.WithCancel(t.Context())
	stop()

	_, err = r.Account(canceled, spec.Image, instanceA, []byte(secret))
	require.ErrorIs(t, err, ErrAccountNotSent)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, f.calls(t))

	f.set(t, "exit", []byte("125"))
	f.set(t, "stderr", []byte(secret))

	_, err = r.Account(t.Context(), spec.Image, instanceA, []byte(secret))
	require.ErrorIs(t, err, ErrAccountNotSent)
	assert.NotContains(t, err.Error(), secret)

	for _, call := range f.calls(t) {
		assert.Empty(t, call.stdin)
	}

	for _, fail := range []string{"overflow", "crash", "cancel"} {
		t.Run(fail, func(t *testing.T) {
			r, f, spec := fakeAccount(t, "docker")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			f.set(t, "stderr", []byte(secret))

			switch fail {
			case "overflow":
				f.set(t, "out."+AccountHelper, make([]byte, AccountMessageLimit+1))
			case "crash":
				f.exitFor(t, 137, "exec", "--interactive", spec.Name, "/usr/local/bin/cavu", AccountHelper)
			case "cancel":
				f.set(t, "sleep", []byte(AccountHelper))
			}

			done := make(chan error, 1)

			go func() {
				_, err := r.runAccount(ctx, spec, []byte(secret))
				done <- err
			}()

			if fail == "cancel" {
				require.Eventually(t, func() bool {
					return slices.ContainsFunc(f.calls(t), func(c fakeCall) bool {
						return c.stdinRead && string(c.stdin) == secret
					})
				}, 5*time.Second, 10*time.Millisecond)
				cancel()
			}

			err := <-done
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrAccountNotSent)
			assert.NotContains(t, err.Error(), secret)

			if fail == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}

			calls := f.calls(t)
			assert.Equal(t, []string{"rm", "--force", spec.Name}, calls[len(calls)-1].argv)
		})
	}
}

func TestOrphanedAccountHelper(t *testing.T) {
	r, f, spec := fakeAccount(t, "docker")
	f.outFor(t, spec.Name, "ps", "--all", "--filter=label="+instanceLabel+"="+instanceA, "--format={{.Names}}")

	require.NoError(t, RemoveOrphans(t.Context(), r, instanceA, nil))

	calls := f.calls(t)
	require.Len(t, calls, 3)
	assert.Equal(t, []string{"rm", "--force", spec.Name}, calls[2].argv)
}
