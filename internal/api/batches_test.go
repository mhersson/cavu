package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quiet is a runnable project that does not publish its changes, so a batch of it cannot start.
const quiet = `{"name": "quiet", "repo_url": "https://example.com/quiet.git", "verify_waived": true, "switches": {"publish": false}}`

// written is every stored task and batch, for the check that a refused request writes nothing.
type written struct {
	Tasks   []taskRecord
	Batches []store.Batch
}

func (f *fixture) written(t *testing.T) written {
	t.Helper()

	bs, err := f.store.Batches(t.Context(), store.BatchFilter{})
	require.NoError(t, err)

	return written{f.record(t), bs}
}

// newBatch makes a batch over the API and returns its id.
func (f *fixture) newBatch(t *testing.T, body string) int64 {
	t.Helper()

	status, got := f.call(t, "POST /api/batches", body)
	require.Equal(t, http.StatusCreated, status, got)

	id, ok := object(t, got)["id"].(float64)
	require.True(t, ok, got)

	return int64(id)
}

// get sends a GET of path, requires 200 and returns the body.
func (f *fixture) get(t *testing.T, path string) string {
	t.Helper()

	status, body := f.call(t, "GET "+path, "")
	require.Equal(t, http.StatusOK, status, body)

	return body
}

// readBatch reads the batch over the API.
func (f *fixture) readBatch(t *testing.T, id int64) map[string]any {
	t.Helper()

	return object(t, f.get(t, fmt.Sprintf("/api/batches/%d", id)))
}

// verify makes the task one of the started batch that published its change
// and ended its run: verified.
func (f *fixture) verify(t *testing.T, taskID int64, batch string) {
	t.Helper()

	f.add(t, taskID, engine.TaskStarted, engine.TaskStartedPayload{Batch: batch})
	f.add(t, taskID, engine.RunStarted, engine.RunStartedPayload{Reason: "initial"})
	f.add(t, taskID, engine.Published, engine.PublishedPayload{
		Branch: engine.BranchName(batch), Head: "9fceb02", Number: 12, URL: "https://example.com/site/pull/12",
	})
	f.add(t, taskID, engine.RunEnded, engine.RunEndedPayload{KeptHome: true})
}

// batchIDs lists the batches with the query and gives their ids in order.
func (f *fixture) batchIDs(t *testing.T, query string) []int64 {
	t.Helper()

	status, body := f.call(t, "GET /api/batches"+query, "")
	require.Equal(t, http.StatusOK, status, body)

	ids := []int64{}
	for _, b := range object(t, body)["batches"].([]any) {
		ids = append(ids, int64(b.(map[string]any)["id"].(float64)))
	}

	return ids
}

func TestBatchesRoundTrip(t *testing.T) {
	f := newServer(t)
	f.addProject(t, site)

	footer := f.task(t, `{"project": "site", "title": "Add a footer", "body": "\n  Below the fold.\nOn every page."}`)
	header := f.task(t, `{"project": "site", "title": "Add a header"}`)

	status, created := f.call(t, "POST /api/batches", fmt.Sprintf(`{"project": "site", "name": "Header and footer", "tasks": [%d, %d]}`, header, footer))
	require.Equal(t, http.StatusCreated, status, created)

	b, err := f.store.Batch(t.Context(), 1)
	require.NoError(t, err)

	row := func(id int64, title, excerpt string, position int) string {
		task, err := f.store.Task(t.Context(), id)
		require.NoError(t, err)

		return fmt.Sprintf(`{"id": %d, "project": "site", "title": %q, "status": "draft", "needs_you": false, "needs": "",
			"needs_you_since": null, "stop_reason": "", "waiting": "", "waiting_until": null, "pull_request_ready": false, "issue": null,
			"created_at": %q, "batch": {"id": 1, "name": "Header and footer", "position": %d, "size": 2},
			"excerpt": %q, "image_count": 0, "depends_on": []`, id, title, rfc3339(task.CreatedAt), position, excerpt)
	}
	batchRow := fmt.Sprintf(`"id": 1, "project": "site", "name": "Header and footer", "status": "draft", "version": 1,
		"size": 2, "verified": 0, "marks": ["draft", "draft"], "needs_you": false, "needs": "", "needs_you_since": null,
		"needs_task": null, "needs_position": null, "stop_reason": "", "task_ids": [%d, %d], "waiting": "",
		"pull_request_ready": false, "created_at": %q, "started_at": null`, header, footer, rfc3339(b.CreatedAt))

	assert.JSONEq(t, `{`+batchRow+`,
		"tasks": [`+row(header, "Add a header", "", 1)+`, "mark": "draft", "duration_ms": 0, "turns": 0, "tokens": 0},
		          `+row(footer, "Add a footer", "Below the fold.", 2)+`, "mark": "draft", "duration_ms": 0, "turns": 0, "tokens": 0}],
		"complete": false, "pull_request": null, "branch": "cavu/header-and-footer",
		"can": {"edit": true, "rename": true, "start": true, "skip": false, "finish": false, "cancel": false, "delete": true},
		"duration_ms": 0, "cost_estimate_usd": 0, "cost_missing_sessions": 0}`, created)
	assert.JSONEq(t, created, f.get(t, "/api/batches/1"))
	assert.JSONEq(t, `{"batches": [{`+batchRow+`}]}`, f.get(t, "/api/batches"))

	assert.JSONEq(t, `{"tasks": [`+row(footer, "Add a footer", "Below the fold.", 2)+`}, `+row(header, "Add a header", "", 1)+`}]}`, f.get(t, "/api/tasks"))

	t.Run("a PATCH changes only the fields it names", func(t *testing.T) {
		for _, tc := range []struct {
			patch   string
			name    string
			tasks   []any
			version int
		}{
			{`{"version": 1, "name": "Footer and header"}`, "Footer and header", []any{float64(header), float64(footer)}, 2},
			{fmt.Sprintf(`{"version": 2, "tasks": [%d, %d]}`, footer, header), "Footer and header", []any{float64(footer), float64(header)}, 3},
			{fmt.Sprintf(`{"version": 3, "name": "Footer only", "tasks": [%d]}`, footer), "Footer only", []any{float64(footer)}, 4},
		} {
			status, body := f.call(t, "PATCH /api/batches/1", tc.patch)
			require.Equal(t, http.StatusOK, status, body)

			got := object(t, body)
			assert.Equal(t, tc.name, got["name"], tc.patch)
			assert.Equal(t, tc.tasks, got["task_ids"], tc.patch)
			assert.EqualValues(t, tc.version, got["version"], tc.patch)
			assert.Equal(t, got, f.readBatch(t, 1), tc.patch)
		}

		assert.Equal(t, "cavu/footer-only", f.readBatch(t, 1)["branch"])
		assert.Nil(t, f.view(t, header)["batch"], "a task taken out is a plain draft")
		assert.Equal(t, 1, f.count(t, header, engine.BatchLeft))
	})
}

func TestBatchActions(t *testing.T) {
	f := newServer(t)
	f.addProject(t, site)

	t.Run("start", func(t *testing.T) {
		first, second := f.task(t, `{"project": "site", "title": "First"}`), f.task(t, `{"project": "site", "title": "Second"}`)
		id := f.newBatch(t, fmt.Sprintf(`{"project": "site", "name": "Two steps", "tasks": [%d, %d]}`, first, second))
		nudges := f.nudges.Load()

		status, body := f.call(t, fmt.Sprintf("POST /api/batches/%d/actions", id), `{"action": "start", "version": 1}`)
		require.Equal(t, http.StatusOK, status, body)

		got := object(t, body)
		assert.Equal(t, "running", got["status"])
		assert.Equal(t, "2030-01-02T03:04:05Z", got["started_at"])
		assert.Equal(t, []any{"waiting", "waiting"}, got["marks"])
		assert.Equal(t, got, f.readBatch(t, id))
		assert.Equal(t, nudges+1, f.nudges.Load(), "a start nudges the scheduler")
		assert.Zero(t, f.count(t, first, engine.TaskStarted), "the scheduler starts the first task, in its pass")
	})

	// started makes a started batch of n tasks and gives its id and its tasks.
	started := func(t *testing.T, name string, n int) (int64, []int64) {
		t.Helper()

		tasks := make([]int64, n)
		for i := range tasks {
			tasks[i] = f.task(t, fmt.Sprintf(`{"project": "site", "title": "Step %d"}`, i+1))
		}

		list, err := json.Marshal(tasks)
		require.NoError(t, err)

		return f.newBatch(t, fmt.Sprintf(`{"project": "site", "name": %q, "tasks": %s, "start": true}`, name, list)), tasks
	}

	// act sends the action from the batch's version, requires 200, checks that
	// the answer is the batch as it is now and that the scheduler was nudged,
	// which starts the next task and cuts a running session, and gives the answer.
	act := func(t *testing.T, id int64, action string) map[string]any {
		t.Helper()

		nudges := f.nudges.Load()

		status, body := f.call(t, fmt.Sprintf("POST /api/batches/%d/actions", id),
			fmt.Sprintf(`{"action": %q, "version": %v}`, action, f.readBatch(t, id)["version"]))
		require.Equal(t, http.StatusOK, status, body)

		got := object(t, body)
		assert.Equal(t, got, f.readBatch(t, id))
		assert.Equal(t, nudges+1, f.nudges.Load(), "the action nudges the scheduler")

		return got
	}

	t.Run("skip", func(t *testing.T) {
		id, tasks := started(t, "Three steps", 3)
		f.verify(t, tasks[0], "Three steps")
		f.ask(t, tasks[1], "Which colour?")

		got := act(t, id, "skip")
		assert.Equal(t, []any{float64(tasks[0]), float64(tasks[2])}, got["task_ids"])
		assert.Equal(t, []any{"verified", "waiting"}, got["marks"])
		assert.Equal(t, "running", got["status"])
		assert.Equal(t, "cancelled", f.view(t, tasks[1])["status"])
		assert.Nil(t, f.view(t, tasks[1])["batch"], "the skipped task is out of the batch")
	})

	t.Run("finish", func(t *testing.T) {
		id, tasks := started(t, "Finished early", 3)
		f.verify(t, tasks[0], "Finished early")
		f.add(t, tasks[1], engine.TaskStarted, engine.TaskStartedPayload{Batch: "Finished early"})
		f.add(t, tasks[1], engine.RunStarted, engine.RunStartedPayload{Reason: "initial"})

		got := act(t, id, "finish")
		assert.Equal(t, []any{float64(tasks[0])}, got["task_ids"])
		assert.Equal(t, []any{"verified"}, got["marks"])
		assert.Equal(t, true, got["complete"])
		assert.Equal(t, "cancelled", f.view(t, tasks[1])["status"])
		assert.Equal(t, "draft", f.view(t, tasks[2])["status"])

		for _, task := range tasks[1:] {
			assert.Nil(t, f.view(t, task)["batch"], "the tasks behind the verified ones are out of the batch")
		}
	})

	t.Run("cancel", func(t *testing.T) {
		id, tasks := started(t, "Called off", 2)
		f.add(t, tasks[0], engine.TaskStarted, engine.TaskStartedPayload{Batch: "Called off"})
		f.add(t, tasks[0], engine.RunStarted, engine.RunStartedPayload{Reason: "initial"})

		got := act(t, id, "cancel")
		assert.Equal(t, "cancelled", got["status"])
		assert.Equal(t, []any{float64(tasks[0])}, got["task_ids"], "a started task stays in its cancelled batch")
		assert.Equal(t, []any{"cancelled"}, got["marks"])
		assert.Equal(t, "draft", f.view(t, tasks[1])["status"])
		assert.Nil(t, f.view(t, tasks[1])["batch"], "a task that never started leaves as a plain draft")
	})

	t.Run("delete", func(t *testing.T) {
		task := f.task(t, `{"project": "site", "title": "Alone"}`)
		id := f.newBatch(t, fmt.Sprintf(`{"project": "site", "name": "Short-lived", "tasks": [%d]}`, task))
		nudges := f.nudges.Load()

		status, body := f.call(t, fmt.Sprintf("POST /api/batches/%d/actions", id), `{"action": "delete", "version": 1}`)
		require.Equal(t, http.StatusNoContent, status, body)
		assert.Empty(t, body)

		status, body = f.call(t, fmt.Sprintf("GET /api/batches/%d", id), "")
		require.Equal(t, http.StatusNotFound, status, body)
		assertError(t, body)

		assert.Nil(t, f.view(t, task)["batch"], "the task stays, as a plain draft")
		assert.Equal(t, "draft", f.view(t, task)["status"])
		assert.Equal(t, nudges, f.nudges.Load())
	})
}

func TestBatchCreateAndStart(t *testing.T) {
	f := newServer(t)
	f.addProject(t, site)
	f.addProject(t, quiet)

	task := f.task(t, `{"project": "site", "title": "First"}`)

	status, body := f.call(t, "POST /api/batches", fmt.Sprintf(`{"project": "site", "name": "Started", "tasks": [%d], "start": true}`, task))
	require.Equal(t, http.StatusCreated, status, body)
	assert.Equal(t, "running", object(t, body)["status"])
	assert.NotNil(t, object(t, body)["started_at"])
	assert.InDelta(t, 1, object(t, body)["version"], 0, "made and started in one write")
	assert.Equal(t, int32(1), f.nudges.Load())

	t.Run("a project that does not publish", func(t *testing.T) {
		tasks := []int64{f.task(t, `{"project": "quiet", "title": "One"}`), f.task(t, `{"project": "quiet", "title": "Two"}`)}
		list := fmt.Sprintf("[%d, %d]", tasks[0], tasks[1])
		before := f.written(t)

		status, body := f.call(t, "POST /api/batches", `{"project": "quiet", "name": "Held", "tasks": `+list+`, "start": true}`)
		require.Equal(t, http.StatusBadRequest, status, body)
		assertError(t, body)
		assert.Equal(t, before, f.written(t), "a refused start makes nothing and writes on no task")
		assert.Equal(t, int32(1), f.nudges.Load())

		for _, id := range tasks {
			assert.Nil(t, f.view(t, id)["batch"])
			assert.Equal(t, "draft", f.view(t, id)["status"])
		}

		f.newBatch(t, `{"project": "quiet", "name": "Held", "tasks": `+list+`}`)
	})
}

// losing is a store on which making a batch always loses to another write.
type losing struct{ *store.Store }

func (losing) CreateBatch(context.Context, store.Batch, []store.TaskAppend) (store.Batch, error) {
	return store.Batch{}, store.ErrConflict
}

func TestBatchCreateThatKeepsLosing(t *testing.T) {
	f := newServer(t, func(s *store.Store) engine.Store { return losing{s} })
	f.addProject(t, site)

	task := f.task(t, `{"project": "site", "title": "First"}`)
	before := f.written(t)

	status, body := f.call(t, "POST /api/batches", fmt.Sprintf(`{"project": "site", "name": "Lost", "tasks": [%d]}`, task))
	require.Equal(t, http.StatusConflict, status, body)
	assertError(t, body)
	assert.Equal(t, before, f.written(t))
}

func TestBatchRequestsRefused(t *testing.T) {
	f := newServer(t)
	f.addProject(t, site)
	f.addProject(t, quiet)
	f.addProject(t, `{"name": "api", "repo_url": "https://example.com/api.git", "verify_waived": true}`)

	free := f.task(t, `{"project": "site", "title": "Free"}`)
	member := f.task(t, `{"project": "site", "title": "Member"}`)
	dependent := f.task(t, fmt.Sprintf(`{"project": "site", "title": "Dependent", "depends_on": [%d]}`, free))
	other := f.task(t, `{"project": "api", "title": "Another project's"}`)

	queued := f.task(t, `{"project": "site", "title": "Queued"}`)
	f.add(t, queued, engine.TaskStarted, struct{}{})

	draft := f.newBatch(t, fmt.Sprintf(`{"project": "site", "name": "Draft", "tasks": [%d]}`, member))

	running, waiting := f.task(t, `{"project": "site", "title": "Running"}`), f.task(t, `{"project": "site", "title": "Waiting"}`)
	started := f.newBatch(t, fmt.Sprintf(`{"project": "site", "name": "Started", "tasks": [%d, %d], "start": true}`, running, waiting))
	f.add(t, running, engine.TaskStarted, engine.TaskStartedPayload{Batch: "Started"})

	held := f.newBatch(t, fmt.Sprintf(`{"project": "quiet", "name": "Held", "tasks": [%d]}`, f.task(t, `{"project": "quiet", "title": "Held"}`)))

	create := func(tasks string) string { return `{"project": "site", "name": "New", "tasks": ` + tasks + `}` }
	edit := func(id int64) string { return fmt.Sprintf("PATCH /api/batches/%d", id) }
	act := func(id int64) string { return fmt.Sprintf("POST /api/batches/%d/actions", id) }

	for _, tc := range []struct {
		name, route, body string
		want              int
	}{
		{"a project that does not exist", "POST /api/batches", fmt.Sprintf(`{"project": "nope", "name": "New", "tasks": [%d]}`, free), http.StatusBadRequest},
		{"no task", "POST /api/batches", create("[]"), http.StatusBadRequest},
		{"no list of tasks", "POST /api/batches", `{"project": "site", "name": "New"}`, http.StatusBadRequest},
		{"a blank name", "POST /api/batches", fmt.Sprintf(`{"project": "site", "name": " ", "tasks": [%d]}`, free), http.StatusBadRequest},
		{"a name with a line break", "POST /api/batches", fmt.Sprintf(`{"project": "site", "name": "New\nbatch", "tasks": [%d]}`, free), http.StatusBadRequest},
		{"a task twice", "POST /api/batches", create(fmt.Sprintf("[%d, %d]", free, free)), http.StatusBadRequest},
		{"a task that does not exist", "POST /api/batches", create("[99]"), http.StatusBadRequest},
		{"a started task", "POST /api/batches", create(fmt.Sprintf("[%d]", queued)), http.StatusBadRequest},
		{"a task of another project", "POST /api/batches", create(fmt.Sprintf("[%d]", other)), http.StatusBadRequest},
		{"a task in another batch", "POST /api/batches", create(fmt.Sprintf("[%d]", member)), http.StatusBadRequest},
		{"a task with dependencies", "POST /api/batches", create(fmt.Sprintf("[%d]", dependent)), http.StatusBadRequest},
		{"an unknown field", "POST /api/batches", fmt.Sprintf(`{"project": "site", "name": "New", "tasks": [%d], "order": "fifo"}`, free), http.StatusBadRequest},
		{"an edit with no version", edit(draft), `{"name": "Renamed"}`, http.StatusBadRequest},
		{"an edit of a version that is not the batch's", edit(draft), `{"version": 0, "name": "Renamed"}`, http.StatusConflict},
		{"an edit to a name with a line break", edit(draft), `{"version": 1, "name": "Re\nnamed"}`, http.StatusBadRequest},
		{"an edit with an unknown field", edit(draft), `{"version": 1, "project": "api"}`, http.StatusBadRequest},
		{"an edit that renames a started batch", edit(started), `{"version": 1, "name": "Renamed"}`, http.StatusBadRequest},
		{"an edit that moves a started task", edit(started), fmt.Sprintf(`{"version": 1, "tasks": [%d, %d]}`, waiting, running), http.StatusBadRequest},
		{"an edit of a batch that does not exist", edit(99), `{"version": 1, "name": "Renamed"}`, http.StatusNotFound},
		{"an edit of an id that is not a number", "PATCH /api/batches/one", `{"version": 1, "name": "Renamed"}`, http.StatusNotFound},
		{"an unknown action", act(draft), `{"action": "merge", "version": 1}`, http.StatusBadRequest},
		{"an action with no version", act(draft), `{"action": "start"}`, http.StatusBadRequest},
		{"an action on a version that is not the batch's", act(draft), `{"action": "start", "version": 0}`, http.StatusConflict},
		{"a delete of a version that is not the batch's", act(draft), `{"action": "delete", "version": 0}`, http.StatusConflict},
		{"an action with an unknown field", act(draft), `{"action": "start", "version": 1, "force": true}`, http.StatusBadRequest},
		{"a start of a started batch", act(started), `{"action": "start", "version": 1}`, http.StatusBadRequest},
		{"a delete of a started batch", act(started), `{"action": "delete", "version": 1}`, http.StatusBadRequest},
		{"a skip in a draft batch", act(draft), `{"action": "skip", "version": 1}`, http.StatusBadRequest},
		{"a skip of a task that waits for no person", act(started), `{"action": "skip", "version": 1}`, http.StatusBadRequest},
		{"a skip of a version that is not the batch's", act(started), `{"action": "skip", "version": 0}`, http.StatusConflict},
		{"a finish of a draft batch", act(draft), `{"action": "finish", "version": 1}`, http.StatusBadRequest},
		{"a finish with no task verified", act(started), `{"action": "finish", "version": 1}`, http.StatusBadRequest},
		{"a finish of a version that is not the batch's", act(started), `{"action": "finish", "version": 0}`, http.StatusConflict},
		{"a cancel of a draft batch", act(draft), `{"action": "cancel", "version": 1}`, http.StatusBadRequest},
		{"a cancel of a version that is not the batch's", act(started), `{"action": "cancel", "version": 0}`, http.StatusConflict},
		{"a cancel of a batch that does not exist", act(99), `{"action": "cancel", "version": 1}`, http.StatusNotFound},
		{"a start of a project's batch that does not publish", act(held), `{"action": "start", "version": 1}`, http.StatusBadRequest},
		{"an action on a batch that does not exist", act(99), `{"action": "start", "version": 1}`, http.StatusNotFound},
		{"a batch that does not exist", "GET /api/batches/99", "", http.StatusNotFound},
		{"a list of a project that does not exist", "GET /api/batches?project=nope", "", http.StatusBadRequest},
		{"a list of a status that does not exist", "GET /api/batches?status=draft,paused", "", http.StatusBadRequest},
		{"a list in an order that does not exist", "GET /api/batches?order=sideways", "", http.StatusBadRequest},
		{"a list with a limit that is not a number", "GET /api/batches?limit=ten", "", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, nudges := f.written(t), f.nudges.Load()

			status, body := f.call(t, tc.route, tc.body)
			require.Equal(t, tc.want, status, body)
			assertError(t, body)
			assert.Equal(t, before, f.written(t), "a refused request writes nothing")
			assert.Equal(t, nudges, f.nudges.Load())
		})
	}
}

func TestBatchListFilters(t *testing.T) {
	f := newServer(t)
	f.addProject(t, site)
	f.addProject(t, `{"name": "api", "repo_url": "https://example.com/api.git", "verify_waived": true}`)

	one := func(project, name string, start bool) int64 {
		task := f.task(t, fmt.Sprintf(`{"project": %q, "title": %q}`, project, name))

		return f.newBatch(t, fmt.Sprintf(`{"project": %q, "name": %q, "tasks": [%d], "start": %t}`, project, name, task, start))
	}

	draft, running, other := one("site", "A draft", false), one("site", "A running batch", true), one("api", "Another draft", false)

	blocked := one("site", "A blocked batch", true)
	task := int64(f.readBatch(t, blocked)["task_ids"].([]any)[0].(float64))
	f.ask(t, task, "Which colour?")

	for _, tc := range []struct {
		query string
		want  []int64
	}{
		{"", []int64{draft, running, other, blocked}},
		{"?project=site", []int64{draft, running, blocked}},
		{"?status=draft", []int64{draft, other}},
		{"?status=running", []int64{running}},
		{"?status=blocked,running&project=site", []int64{running, blocked}},
		{"?status=done,cancelled", []int64{}},
		{"?order=newest", []int64{blocked, other, running, draft}},
		{"?order=newest&limit=2", []int64{blocked, other}},
		{"?order=oldest&limit=1&status=draft", []int64{draft}},
	} {
		t.Run("filtered by "+tc.query, func(t *testing.T) {
			assert.Equal(t, tc.want, f.batchIDs(t, tc.query))
		})
	}

	t.Run("the batch that needs a person", func(t *testing.T) {
		status, body := f.call(t, "GET /api/batches?status=blocked", "")
		require.Equal(t, http.StatusOK, status, body)

		rows := object(t, body)["batches"].([]any)
		require.Len(t, rows, 1)

		got := rows[0].(map[string]any)
		assert.Equal(t, true, got["needs_you"])
		assert.Equal(t, engine.ClearAnswer, got["needs"])
		assert.EqualValues(t, task, got["needs_task"])
		assert.EqualValues(t, 1, got["needs_position"])
		assert.Equal(t, engine.StopQuestion, got["stop_reason"])
	})
}

func TestTaskListLeavesMembersOut(t *testing.T) {
	f := newServer(t)
	f.addProject(t, site)
	f.addProject(t, `{"name": "api", "repo_url": "https://example.com/api.git", "verify_waived": true}`)

	plain := f.task(t, `{"project": "site", "title": "Plain"}`)
	member := f.task(t, `{"project": "site", "title": "Member"}`)
	elsewhere := f.task(t, `{"project": "api", "title": "Elsewhere"}`)
	f.newBatch(t, fmt.Sprintf(`{"project": "site", "name": "One", "tasks": [%d]}`, member))

	for _, tc := range []struct {
		query string
		want  []int64
	}{
		{"", []int64{plain, member, elsewhere}},
		{"?batch=none", []int64{plain, elsewhere}},
		{"?batch=none&project=site&status=draft", []int64{plain}},
		{"?batch=none&order=newest&limit=1", []int64{elsewhere}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			assert.Equal(t, tc.want, f.listed(t, tc.query))
		})
	}

	for _, query := range []string{"?batch=all", "?batch=1"} {
		t.Run("refused: "+query, func(t *testing.T) {
			status, body := f.call(t, "GET /api/tasks"+query, "")
			require.Equal(t, http.StatusBadRequest, status, body)
			assertError(t, body)
		})
	}

	assert.True(t, slices.Contains(f.listed(t, "?status=draft"), member), "without batch=none a member is listed")
}
