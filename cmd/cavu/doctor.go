package main

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/mhersson/cavu/internal/doctor"
	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proxy"
)

func init() {
	commands["doctor"] = command{
		summary: "doctor: check the runtime, the image, the settings, the endpoint and the forge",
		run:     runDoctorVerb,
	}
}

// runDoctor is the seam the unit tests replace: the real one drives containers.
var runDoctor = doctor.Run

func runDoctorVerb(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer) error {
	f := newVerbFlags("cavu doctor [--data-dir DIR]", stderr)
	if _, err := f.parse(args, 0); err != nil {
		return err
	}

	a, err := f.open(ctx)
	if err != nil {
		return err
	}
	defer a.close()

	// The checks run under run and task id 0, as a project check does.
	if err := a.lock(roleVerb); a.serverHolds(err) {
		return fmt.Errorf("a cavu server is running on %s; the doctor runs only while none is", a.dir)
	} else if err != nil {
		return err
	}

	d, err := a.doctorDeps(ctx)
	if err != nil {
		return err
	}

	// doctor.Run masked each check; nothing here adds to what it prints.
	checks := runDoctor(ctx, d)
	for _, c := range checks {
		printCheckLine(stdout, c)
	}

	if doctor.ExitCode(checks) != 0 {
		return exitError{code: 1}
	}

	return nil
}

func (a *app) doctorDeps(ctx context.Context) (doctor.Deps, error) {
	settings, err := a.store.Settings(ctx)
	if err != nil {
		return doctor.Deps{}, err
	}

	f, bundle, err := a.forgeClient(ctx)
	if err != nil {
		return doctor.Deps{}, err
	}

	d := doctor.Deps{
		Version:      version,
		AgentVersion: claudecode.Version,
		CodexVersion: codex.Version,
		CodexProbe:   codex.Probe,
		Settings:     settings,
		CABundle:     bundle,
		Forge:        f,
		Drivers:      installedDrivers(),
	}

	switch settings["harness"] {
	case "", engine.HarnessClaudeCode:
		d.Credential, _, d.CredentialErr = a.vault.GetForMode(ctx, engine.SecretEndpointCredential, settings["endpoint_mode"])
	case engine.HarnessCodex:
		status, readErr := a.accounts.Status(ctx)
		d.CredentialErr, d.InvalidClient = readErr, status.InvalidClient

		if readErr == nil && !status.InvalidClient && status.State == codex.Connected {
			d.Connection, d.CredentialErr = a.accounts.Connection(ctx)
			if d.Connection != "" && d.CredentialErr == nil {
				d.Authorize, d.CredentialErr = a.doctorGrant(ctx, d.Connection)
			}
		}
	}

	// Doctor skips forge checks when the App ID cannot be read from settings.
	cfg, _ := engine.ReadSettings(settings)

	ps, err := a.store.Projects(ctx)
	if err != nil {
		return doctor.Deps{}, err
	}

	for _, p := range ps {
		dp := doctor.Project{
			ID: p.ID, Name: p.Name, RepoURL: p.RepoURL, BaseBranch: p.BaseBranch, Publish: engine.ProjectSwitches(p)["publish"],
			Credential: p.ForgeCredential,
		}
		dp.Access, dp.AccessErr = engine.ForgeAccessOf(ctx, a.store, a.vault, cfg.Repo.Access.AppID, p)
		d.Projects = append(d.Projects, dp)
	}

	return d, nil
}

// Both invocations share one login generation and one in-memory budget.
// The doctor checks the image before either proxy can request a credential.
func (a *app) doctorGrant(ctx context.Context, connection string) (proxy.Authorize, error) {
	if a.held == nil || a.image != "" {
		return nil, engine.ErrInferenceStale
	}

	var admitted atomic.Int64

	claim := engine.InferenceClaim{Connection: connection, Limit: doctor.CodexRequests}

	return bindInference(ctx, a.accounts, claim, func(ctx context.Context, c engine.InferenceClaim, seq int) error {
		if seq > c.Limit {
			return engine.ErrInferenceLimit
		}

		if seq < 1 || !admitted.CompareAndSwap(int64(seq-1), int64(seq)) {
			return engine.ErrInferenceStale
		}

		return ctx.Err()
	})
}

func printCheckLine(w io.Writer, c doctor.Check) {
	status := "FAIL"

	switch {
	case c.Skipped:
		status = "skipped"
	case c.Warning:
		status = "warning"
	case c.OK:
		status = "ok"
	}

	fmt.Fprintf(w, "%-12s %-8s %s\n", c.Name, status, c.Detail)

	if c.Fix != "" && (!c.OK || c.Warning) {
		fmt.Fprintf(w, "%-12s %-8s fix: %s\n", "", "", c.Fix)
	}
}
