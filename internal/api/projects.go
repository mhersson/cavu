package api

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
)

// projectJSON is a project as the API shows it. Its lists and maps are
// copies that are never nil, so they go out as [] and {}, never null.
type projectJSON struct {
	ID              int64             `json:"id"`
	Name            string            `json:"name"`
	RepoURL         string            `json:"repo_url"`
	BaseBranch      string            `json:"base_branch"`
	SetupCommand    string            `json:"setup_command"`
	VerifyCommand   string            `json:"verify_command"`
	VerifyWaived    bool              `json:"verify_waived"`
	ToolOverrides   map[string]string `json:"tool_overrides"`
	EgressHosts     []string          `json:"egress_hosts"`
	Env             map[string]string `json:"env"`
	SecretVars      []string          `json:"secret_vars"`
	Switches        map[string]bool   `json:"switches"`
	Caps            map[string]string `json:"caps"`
	NoCI            bool              `json:"no_ci"`
	IgnoredChecks   []string          `json:"ignored_checks"`
	ReviewBots      []string          `json:"review_bots"`
	ForgeCredential string            `json:"forge_credential"`
	ImportIssues    bool              `json:"import_issues"`
	ImportSince     *time.Time        `json:"import_since"`
	IssueImages     bool              `json:"issue_images"`
	ImportFault     string            `json:"import_fault"`
	ImportFaultAt   *time.Time        `json:"import_fault_at"`
	Runnable        bool              `json:"runnable"`
	Baseline        *baselineJSON     `json:"baseline"`
	Check           checkJSON         `json:"check"`
}

type baselineJSON struct {
	Commit string    `json:"commit"`
	Passed bool      `json:"passed"`
	At     time.Time `json:"at"`
	Output string    `json:"output"`
}

type checkJSON struct {
	RequestedAt      *time.Time `json:"requested_at"`
	StartedAt        *time.Time `json:"started_at"`
	Tools            []string   `json:"tools"`
	IgnoredTools     []string   `json:"ignored_tools"`
	NodeManifests    []string   `json:"node_manifests"`
	FailedStep       string     `json:"failed_step"`
	VerifySuggestion string     `json:"verify_suggestion"`
	Fault            string     `json:"fault"`
	Commit           string     `json:"commit"`
	Output           string     `json:"output"`
}

func (s *server) projectView(p store.Project) projectJSON {
	c := p.CheckResult
	v := projectJSON{
		ID: p.ID, Name: p.Name, RepoURL: p.RepoURL, BaseBranch: p.BaseBranch,
		SetupCommand: p.SetupCommand, VerifyCommand: p.VerifyCommand, VerifyWaived: p.VerifyWaived,
		ToolOverrides: maps.Collect(maps.All(p.ToolOverrides)), EgressHosts: append([]string{}, p.EgressHosts...),
		Env: maps.Collect(maps.All(p.Env)), SecretVars: append([]string{}, p.SecretVars...),
		Switches: engine.ProjectSwitches(p), Caps: maps.Collect(maps.All(p.Caps)),
		NoCI: p.Forge.NoCI, IgnoredChecks: append([]string{}, p.Forge.IgnoredChecks...), ReviewBots: append([]string{}, p.Forge.ReviewBots...),
		ForgeCredential: p.ForgeCredential, ImportIssues: p.Issues.Since != nil, IssueImages: p.Issues.Images, ImportFault: p.ImportFault,
		Runnable: engine.Runnable(p),
		Check: checkJSON{
			Tools: append([]string{}, c.Tools...), IgnoredTools: append([]string{}, c.IgnoredTools...), NodeManifests: append([]string{}, c.NodeManifests...),
			FailedStep: c.FailedStep, VerifySuggestion: c.VerifySuggestion, Fault: c.Fault, Commit: c.BaseCommit, Output: c.Output,
		},
	}

	if b := p.Baseline; b != nil {
		v.Baseline = &baselineJSON{Commit: b.Commit, Passed: b.Passed, At: b.At.UTC(), Output: b.Output}
	}

	if at := p.Issues.Since; at != nil {
		v.ImportSince = new(at.UTC())
	}

	if at := p.ImportFaultAt; at != nil {
		v.ImportFaultAt = new(at.UTC())
	}

	if at := p.CheckRequestedAt; at != nil {
		v.Check.RequestedAt = new(at.UTC())
	}

	if at := s.CheckStarted(p.ID); !at.IsZero() {
		v.Check.StartedAt = new(at.UTC())
	}

	return v
}

// projectFields are what a request may set on a project. A field left out, or
// null, keeps its value.
type projectFields struct {
	RepoURL         *string            `json:"repo_url"`
	BaseBranch      *string            `json:"base_branch"`
	SetupCommand    *string            `json:"setup_command"`
	VerifyCommand   *string            `json:"verify_command"`
	VerifyWaived    *bool              `json:"verify_waived"`
	ToolOverrides   *map[string]string `json:"tool_overrides"`
	EgressHosts     *[]string          `json:"egress_hosts"`
	Env             *map[string]string `json:"env"`
	ForgeCredential *string            `json:"forge_credential"`
	NoCI            *bool              `json:"no_ci"`
	IgnoredChecks   *[]string          `json:"ignored_checks"`
	ReviewBots      *[]string          `json:"review_bots"`
	ImportIssues    *bool              `json:"import_issues"`
	IssueImages     *bool              `json:"issue_images"`
	Switches        map[string]bool    `json:"switches"` // merged per key
	Caps            map[string]string  `json:"caps"`     // merged per key; an empty value removes the cap
	Secrets         map[string]string  `json:"secrets"`  // variable to value; an empty value removes the variable
}

// apply writes the fields over p at now, which a newly turned on import of
// issues starts from. What p may hold is the engine's to refuse.
func (f projectFields) apply(p *store.Project, now time.Time) {
	set(&p.RepoURL, f.RepoURL)
	set(&p.BaseBranch, f.BaseBranch)
	set(&p.SetupCommand, f.SetupCommand)
	set(&p.VerifyCommand, f.VerifyCommand)
	set(&p.VerifyWaived, f.VerifyWaived)
	set(&p.ToolOverrides, f.ToolOverrides)
	set(&p.EgressHosts, f.EgressHosts)
	set(&p.Env, f.Env)
	set(&p.ForgeCredential, f.ForgeCredential)
	set(&p.Forge.NoCI, f.NoCI)
	set(&p.Forge.IgnoredChecks, f.IgnoredChecks)
	set(&p.Forge.ReviewBots, f.ReviewBots)
	set(&p.Issues.Images, f.IssueImages)

	if f.ImportIssues != nil {
		engine.SetIssueImport(p, *f.ImportIssues, now)
	}

	sw := map[string]bool{}
	maps.Copy(sw, p.Switches)
	maps.Copy(sw, f.Switches)
	p.Switches = sw

	caps := map[string]string{}
	maps.Copy(caps, p.Caps)
	maps.Copy(caps, f.Caps)
	p.Caps = caps

	// A variable keeps its place, since the baseline rests on the list as it is.
	for _, name := range slices.Sorted(maps.Keys(f.Secrets)) {
		switch i := slices.Index(p.SecretVars, name); {
		case f.Secrets[name] == "" && i >= 0:
			p.SecretVars = slices.Delete(p.SecretVars, i, i+1)
		case f.Secrets[name] != "" && i < 0:
			p.SecretVars = append(p.SecretVars, name)
		}
	}
}

func set[T any](dst, v *T) {
	if v != nil {
		*dst = *v
	}
}

func (s *server) projects(w http.ResponseWriter, r *http.Request) error {
	ps, err := s.Store.Projects(r.Context())
	if err != nil {
		return err
	}

	out := make([]projectJSON, len(ps))
	for i, p := range ps {
		out[i] = s.projectView(p)
	}

	reply(w, http.StatusOK, map[string][]projectJSON{"projects": out})

	return nil
}

// createProject stores the project before it seals its secrets, so a refused project seals none.
func (s *server) createProject(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name string `json:"name"`
		projectFields
	}

	if err := decode(w, r, &in); err != nil {
		return err
	}

	p := store.Project{Name: in.Name, BaseBranch: "main"}
	in.apply(&p, s.Loop.Now())

	p, err := engine.AddProject(r.Context(), s.Store, p)
	if err != nil {
		return err
	}

	if err := s.seal(r.Context(), in.Secrets, func(v string) string { return engine.ProjectSecretName(p.Name, v) }); err != nil {
		return err
	}

	reply(w, http.StatusCreated, s.projectView(p))

	return nil
}

func (s *server) project(w http.ResponseWriter, r *http.Request) error {
	return s.replyProject(w, r, http.StatusOK)
}

// editProject has no name to change: a project's secrets are sealed under it.
func (s *server) editProject(w http.ResponseWriter, r *http.Request) error {
	var in projectFields
	if err := decode(w, r, &in); err != nil {
		return err
	}

	p, err := s.stored(r)
	if err != nil {
		return err
	}

	in.apply(&p, s.Loop.Now())

	if err := engine.EditProject(r.Context(), s.Store, p); err != nil {
		return err
	}

	if err := s.seal(r.Context(), in.Secrets, func(v string) string { return engine.ProjectSecretName(p.Name, v) }); err != nil {
		return err
	}

	return s.replyProject(w, r, http.StatusOK)
}

func (s *server) removeProject(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}

	if err := s.Loop.RemoveProject(r.Context(), id); err != nil {
		return err
	}

	w.WriteHeader(http.StatusNoContent)

	return nil
}

func (s *server) requestCheck(w http.ResponseWriter, r *http.Request) error {
	p, err := s.stored(r)
	if err != nil {
		return err
	}

	if err := s.Loop.RequestCheck(r.Context(), p.ID); err != nil {
		return err
	}

	s.Nudge()

	return s.replyProject(w, r, http.StatusAccepted)
}

// stored reads the live project the path names; a removed one is unknown.
func (s *server) stored(r *http.Request) (store.Project, error) {
	id, err := pathID(r)
	if err != nil {
		return store.Project{}, err
	}

	p, err := s.Store.Project(r.Context(), id)
	if err == nil && p.RemovedAt != nil {
		err = store.ErrNotFound
	}

	if err != nil {
		return store.Project{}, fmt.Errorf("project %d: %w", id, err)
	}

	return p, nil
}

// replyProject answers with the project the path names, as stored.
func (s *server) replyProject(w http.ResponseWriter, r *http.Request, status int) error {
	p, err := s.stored(r)
	if err != nil {
		return err
	}

	reply(w, status, s.projectView(p))

	return nil
}
