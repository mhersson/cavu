package store

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func importOf(projectID, issueID int64) (Import, Task, Event) {
	created := time.UnixMilli(1_800_000_000_000)

	return Import{ProjectID: projectID, Repo: "github.com/42", IssueID: issueID, Number: 7, URL: "https://github.com/o/r/issues/7", CreatedAt: created},
		Task{ProjectID: projectID, Title: "Crash on save", Body: "It crashes.", Requester: "github"},
		Event{Type: "issue_imported", Actor: "engine", Payload: json.RawMessage(`{"number":7}`)}
}

func TestImportIssueStoresTaskEventAndImport(t *testing.T) {
	t.Parallel()

	s := openTest(t)
	ctx := t.Context()

	p, err := s.CreateProject(ctx, Project{Name: "p"})
	require.NoError(t, err)

	im, task, first := importOf(p.ID, 900)

	got, created, err := s.ImportIssue(ctx, im, task, first, ImportWindow{})
	require.NoError(t, err)
	require.True(t, created)
	require.NotZero(t, got.ID)
	require.NotZero(t, got.TaskID)

	stored, err := s.Task(ctx, got.TaskID)
	require.NoError(t, err)
	assert.Equal(t, "Crash on save", stored.Title)
	assert.Equal(t, "It crashes.", stored.Body)
	assert.Equal(t, "github", stored.Requester)

	evs, err := s.Events(ctx, got.TaskID, 0, 0)
	require.NoError(t, err)
	require.Len(t, evs, 1)
	assert.Equal(t, "issue_imported", evs[0].Type)

	all, err := s.Imports(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, got.TaskID, all[0].TaskID)
	assert.Equal(t, int64(900), all[0].IssueID)
	assert.Equal(t, "github.com/42", all[0].Repo)
	assert.True(t, im.CreatedAt.Equal(all[0].CreatedAt))
}

func TestImportIssueIsOncePerRepositoryAndIssue(t *testing.T) {
	t.Parallel()

	s := openTest(t)
	ctx := t.Context()

	p, err := s.CreateProject(ctx, Project{Name: "p"})
	require.NoError(t, err)

	other, err := s.CreateProject(ctx, Project{Name: "other"})
	require.NoError(t, err)

	im, task, first := importOf(p.ID, 900)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		errs    []error
		taskIDs = map[int64]bool{}
	)

	// Deliveries at the same time, and one to another project on the same repository.
	for i := range 8 {
		wg.Go(func() {
			in, tk := im, task
			if i == 7 {
				in.ProjectID, tk.ProjectID = other.ID, other.ID
			}

			got, made, err := s.ImportIssue(ctx, in, tk, first, ImportWindow{})

			mu.Lock()
			defer mu.Unlock()

			errs = append(errs, err)
			taskIDs[got.TaskID] = true

			if made {
				created++
			}
		})
	}

	wg.Wait()

	for _, err := range errs {
		require.NoError(t, err)
	}

	assert.Equal(t, 1, created)
	assert.Len(t, taskIDs, 1, "every delivery finds the one import")

	tasks, err := s.Tasks(ctx, false)
	require.NoError(t, err)
	assert.Len(t, tasks, 1, "no task beside the import's")

	// A later delivery, as after a restart, finds it too; another issue is another import.
	again, made, err := s.ImportIssue(ctx, im, task, first, ImportWindow{})
	require.NoError(t, err)
	assert.False(t, made)
	assert.True(t, taskIDs[again.TaskID])

	_, made, err = s.ImportIssue(ctx, importIssueID(im, 901), task, first, ImportWindow{})
	require.NoError(t, err)
	assert.True(t, made)

	moved := im
	moved.Repo = "github.com/43"
	_, made, err = s.ImportIssue(ctx, moved, task, first, ImportWindow{})
	require.NoError(t, err)
	assert.True(t, made, "the same id on another repository is another issue")
}

func importIssueID(im Import, id int64) Import {
	im.IssueID = id

	return im
}

func TestImportIssueOfARemovedProjectIsNotFound(t *testing.T) {
	t.Parallel()

	s := openTest(t)
	ctx := t.Context()

	p, err := s.CreateProject(ctx, Project{Name: "p"})
	require.NoError(t, err)
	require.NoError(t, s.RemoveProject(ctx, p.ID, time.Now(), "project.p."))

	im, task, first := importOf(p.ID, 900)

	_, _, err = s.ImportIssue(ctx, im, task, first, ImportWindow{})
	require.ErrorIs(t, err, ErrNotFound)

	all, err := s.Imports(ctx)
	require.NoError(t, err)
	assert.Empty(t, all)
}

func TestProjectKeepsItsIssuePolicy(t *testing.T) {
	t.Parallel()

	s := openTest(t)
	ctx := t.Context()

	since := time.UnixMilli(1_800_000_000_000)

	p, err := s.CreateProject(ctx, Project{Name: "p", Issues: IssuePolicy{Since: &since, Images: true}})
	require.NoError(t, err)

	got, err := s.Project(ctx, p.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Issues.Since)
	assert.True(t, since.Equal(*got.Issues.Since))
	assert.True(t, got.Issues.Images)

	got.Issues = IssuePolicy{}
	require.NoError(t, s.UpdateProject(ctx, got))

	got, err = s.Project(ctx, p.ID)
	require.NoError(t, err)
	assert.Nil(t, got.Issues.Since)
	assert.False(t, got.Issues.Images)
}

func TestImportFaultIsWrittenAloneAndKeptByAProjectWrite(t *testing.T) {
	t.Parallel()

	s := openTest(t)
	ctx := t.Context()

	p, err := s.CreateProject(ctx, Project{Name: "p"})
	require.NoError(t, err)

	at := time.UnixMilli(1_800_000_000_000)
	require.NoError(t, s.SetImportFault(ctx, p.ID, "forge: 403 Resource not accessible by integration", at, WindowOf(p)))

	// A write of the whole project read before the fault keeps the fault.
	p.SetupCommand = "make deps"
	require.NoError(t, s.UpdateProject(ctx, p))

	got, err := s.Project(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, "make deps", got.SetupCommand)
	assert.Equal(t, "forge: 403 Resource not accessible by integration", got.ImportFault)
	require.NotNil(t, got.ImportFaultAt)
	assert.True(t, at.Equal(*got.ImportFaultAt))

	require.NoError(t, s.SetImportFault(ctx, p.ID, "", at, WindowOf(p)))

	got, err = s.Project(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, got.ImportFault)
	assert.Nil(t, got.ImportFaultAt)

	require.ErrorIs(t, s.SetImportFault(ctx, p.ID+1, "x", at, WindowOf(p)), ErrNotFound)
}

func TestALooksWritesHoldOnlyForTheWindowItRead(t *testing.T) {
	t.Parallel()

	s := openTest(t)
	ctx := t.Context()

	since := time.UnixMilli(1_800_000_000_000)

	p, err := s.CreateProject(ctx, Project{Name: "p", RepoURL: "https://github.com/o/r.git", Issues: IssuePolicy{Since: &since}})
	require.NoError(t, err)

	read := WindowOf(p)
	at := since.Add(time.Hour)

	require.NoError(t, s.SetImportCursor(ctx, p.ID, at, 10, read))

	got, err := s.Project(ctx, p.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ImportCursor)
	assert.True(t, at.Equal(*got.ImportCursor))
	assert.Equal(t, 10, got.ImportPage, "the page the next look starts at, beside the cursor")

	// The project moves to another repository, then import is turned off and on.
	moves := []func(p *Project){
		func(p *Project) { p.RepoURL = "https://github.com/o/other.git" },
		func(p *Project) { p.Issues.Since = nil },
		func(p *Project) { p.Issues.Since = new(since.Add(time.Minute)) },
	}

	for _, move := range moves {
		now := got
		move(&now)
		require.NoError(t, s.UpdateProject(ctx, now))

		im, task, first := importOf(p.ID, 900)

		_, _, err = s.ImportIssue(ctx, im, task, first, read)
		require.ErrorIs(t, err, ErrWindowMoved)
		require.ErrorIs(t, s.SetImportFault(ctx, p.ID, "forge: 403", at, read), ErrWindowMoved)
		require.ErrorIs(t, s.SetImportCursor(ctx, p.ID, at.Add(time.Hour), 1, read), ErrWindowMoved)
	}

	all, err := s.Imports(ctx)
	require.NoError(t, err)
	assert.Empty(t, all, "a look of the old window imports nothing")

	tasks, err := s.Tasks(ctx, false)
	require.NoError(t, err)
	assert.Empty(t, tasks)

	got, err = s.Project(ctx, p.ID)
	require.NoError(t, err)
	assert.Empty(t, got.ImportFault)
	assert.True(t, at.Equal(*got.ImportCursor))

	require.NoError(t, s.ResetImportLook(ctx, p.ID))

	got, err = s.Project(ctx, p.ID)
	require.NoError(t, err)
	assert.Nil(t, got.ImportCursor)
	assert.Nil(t, got.ImportFaultAt)
	assert.Zero(t, got.ImportPage)
}
