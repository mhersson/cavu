package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
)

func TestProjectIssueImportSettings(t *testing.T) {
	f := newServer(t)

	status, body := f.call(t, "POST /api/projects", `{"name": "web", "repo_url": "https://github.com/o/web.git"}`)
	require.Equal(t, http.StatusCreated, status, body)

	p := object(t, body)
	assert.Equal(t, false, p["import_issues"], "import starts off")
	assert.Nil(t, p["import_since"])
	assert.Equal(t, false, p["issue_images"])

	status, body = f.call(t, "PATCH /api/projects/1", `{"import_issues": true}`)
	require.Equal(t, http.StatusOK, status, body)

	p = object(t, body)
	assert.Equal(t, true, p["import_issues"])
	assert.Equal(t, rfc3339(f.clock.Now()), p["import_since"], "the window opens when import is turned on")

	f.clock.add(time.Hour)

	status, body = f.call(t, "PATCH /api/projects/1", `{"import_issues": true, "issue_images": true}`)
	require.Equal(t, http.StatusOK, status, body)

	p = object(t, body)
	assert.Equal(t, rfc3339(f.clock.Now().Add(-time.Hour)), p["import_since"], "turning it on again while on keeps the window")
	assert.Equal(t, true, p["issue_images"])

	status, body = f.call(t, "PATCH /api/projects/1", `{"import_issues": false}`)
	require.Equal(t, http.StatusOK, status, body)
	assert.Nil(t, object(t, body)["import_since"])

	f.clock.add(time.Hour)

	status, body = f.call(t, "PATCH /api/projects/1", `{"import_issues": true}`)
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, rfc3339(f.clock.Now()), object(t, body)["import_since"], "turned on again, a new window opens")

	stored, err := f.store.Project(t.Context(), 1)
	require.NoError(t, err)
	require.NoError(t, f.store.SetImportFault(t.Context(), 1, "forge: 403 Resource not accessible by integration", f.clock.Now(), store.WindowOf(stored)))

	p = object(t, f.get(t, "/api/projects/1"))
	assert.Equal(t, "forge: 403 Resource not accessible by integration", p["import_fault"], "a failed look is the project's to show")
	assert.Equal(t, rfc3339(f.clock.Now()), p["import_fault_at"])
}

// heldIssue stores a draft imported from issue number of the project, as an
// import writes it, and returns its id.
func (f *fixture) heldIssue(t *testing.T, projectID int64, number int) int64 {
	t.Helper()

	url := fmt.Sprintf("https://github.com/o/web/issues/%d", number)
	payload, err := json.Marshal(engine.IssueImportedPayload{Number: number, URL: url})
	require.NoError(t, err)

	im, _, err := f.store.ImportIssue(t.Context(),
		store.Import{ProjectID: projectID, Repo: "github.com/1", IssueID: int64(number), Number: number, URL: url, CreatedAt: f.clock.Now()},
		store.Task{ProjectID: projectID, Title: "Issue", Body: "Body\n\nGitHub issue: " + url, Requester: engine.ImportRequester},
		store.Event{Type: engine.IssueImported, Actor: "engine", Payload: payload}, store.WindowOf(f.projectRow(t, projectID)))
	require.NoError(t, err)

	return im.TaskID
}

// screened records the end of a screen of the task's issue.
func (f *fixture) screened(t *testing.T, taskID int64, p engine.ScreenEndedPayload) {
	t.Helper()

	raw, err := json.Marshal(p)
	require.NoError(t, err)

	_, err = f.store.Append(t.Context(), taskID, -1, []store.Event{
		{Type: engine.ScreenStarted, Actor: "engine", Payload: json.RawMessage(`{}`)},
		{Type: engine.ScreenEnded, Actor: "runner", Payload: raw},
	}, nil)
	require.NoError(t, err)
}

func TestHeldIssuesStartOnNoRoute(t *testing.T) {
	f := newServer(t)

	status, body := f.call(t, "POST /api/projects", `{"name": "web", "repo_url": "https://github.com/o/web.git", "verify_waived": true}`)
	require.Equal(t, http.StatusCreated, status, body)

	screening, flaggedID := f.heldIssue(t, 1, 7), f.heldIssue(t, 1, 8)
	f.screened(t, flaggedID, engine.ScreenEndedPayload{Outcome: engine.ScreenFlag, Trigger: "A raw IP address."})

	cs := f.client(t)

	for _, id := range []int64{screening, flaggedID} {
		status, body := f.call(t, fmt.Sprintf("POST /api/tasks/%d/actions", id), `{"action": "start"}`)
		assert.Equal(t, http.StatusBadRequest, status, body)

		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "run_task", Arguments: map[string]any{"id": id}})
		require.NoError(t, err)
		refused(t, res)

		status, body = f.call(t, "POST /api/batches", fmt.Sprintf(`{"project": "web", "name": "Fixes", "tasks": [%d], "start": true}`, id))
		assert.Equal(t, http.StatusBadRequest, status, body)
	}

	v := object(t, f.get(t, fmt.Sprintf("/api/tasks/%d", screening)))
	assert.Equal(t, "draft", v["status"])
	assert.Equal(t, false, v["needs_you"], "a screen in progress asks nothing of a person")
	assert.Equal(t, "github", v["requester"])

	issue, ok := v["issue"].(map[string]any)
	require.True(t, ok, "%v", v["issue"])
	assert.Equal(t, "screening", issue["screen"])
	assert.InDelta(t, 7, issue["number"], 0)
	assert.Equal(t, "https://github.com/o/web/issues/7", issue["url"])

	v = object(t, f.get(t, fmt.Sprintf("/api/tasks/%d", flaggedID)))
	assert.Equal(t, engine.NeedsFlagged, v["needs"])
	assert.Equal(t, "A raw IP address.", v["issue"].(map[string]any)["trigger"]) //nolint:forcetypeassert // checked above for the other

	var needing []any

	require.NoError(t, json.Unmarshal([]byte(f.get(t, "/api/tasks?needs_you=true")), &struct{ Tasks *[]any }{&needing}))
	require.Len(t, needing, 1, "only the flagged issue asks for a person")
	row := needing[0].(map[string]any) //nolint:forcetypeassert // a list of objects
	assert.InDelta(t, flaggedID, row["id"], 0)
	assert.Equal(t, "flagged", row["issue"].(map[string]any)["screen"]) //nolint:forcetypeassert // an object

	tools, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)

	for _, tl := range tools.Tools {
		assert.NotContains(t, []string{"approve", "dismiss", "approve_issue", "dismiss_issue"}, tl.Name, "a review decision is a person's")
	}
}

func TestApproveAndDismissAFlaggedIssue(t *testing.T) {
	f := newServer(t)

	status, body := f.call(t, "POST /api/projects", `{"name": "web", "repo_url": "https://github.com/o/web.git", "verify_waived": true}`)
	require.Equal(t, http.StatusCreated, status, body)

	approved, dismissed := f.heldIssue(t, 1, 7), f.heldIssue(t, 1, 8)
	for _, id := range []int64{approved, dismissed} {
		f.screened(t, id, engine.ScreenEndedPayload{Outcome: engine.ScreenFlag, Trigger: "A hidden comment."})
	}

	// The owner's session, as the web app holds it.
	session := f.login(t)
	act := func(id int64, action string) (int, map[string]any) {
		status, body := f.asOwner(t, session, fmt.Sprintf("POST /api/tasks/%d/actions", id), `{"action": "`+action+`"}`)
		if status != http.StatusOK {
			return status, nil
		}

		return status, object(t, body)
	}

	status, v := act(approved, "approve")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "draft", v["status"], "approval starts nothing")
	assert.Equal(t, "approved", v["issue"].(map[string]any)["screen"]) //nolint:forcetypeassert // an object
	assert.Equal(t, false, v["needs_you"])

	status, _ = act(approved, "dismiss")
	assert.Equal(t, http.StatusBadRequest, status, "an approved issue is no longer flagged")

	status, v = act(approved, "start")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "queued", v["status"])

	status, v = act(dismissed, "dismiss")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "cancelled", v["status"])
	assert.Equal(t, "dismissed", v["issue"].(map[string]any)["screen"]) //nolint:forcetypeassert // an object
	assert.NotContains(t, v, "restore", "a dismissed issue cannot be restored")

	status, _ = act(dismissed, "restore")
	assert.Equal(t, http.StatusBadRequest, status)

	status, _ = act(dismissed, "approve")
	assert.Equal(t, http.StatusBadRequest, status)
}

// asOwner sends route with body under the owner's session cookie, as the web app does.
func (f *fixture) asOwner(t *testing.T, session *http.Cookie, route, body string) (int, string) {
	t.Helper()

	r := f.request(t, route, body)
	r.AddCookie(session)
	r.Header.Set("X-CAVU-CSRF", "1")

	resp, got := send(t, r)

	return resp.StatusCode, got
}

func TestAnAPITokenCannotDecideOnAFlaggedIssue(t *testing.T) {
	f := newServer(t)

	status, body := f.call(t, "POST /api/projects", `{"name": "web", "repo_url": "https://github.com/o/web.git", "verify_waived": true}`)
	require.Equal(t, http.StatusCreated, status, body)

	id := f.heldIssue(t, 1, 7)
	f.screened(t, id, engine.ScreenEndedPayload{Outcome: engine.ScreenFlag, Trigger: "A hidden comment."})

	for _, action := range []string{"approve", "dismiss"} {
		status, body := f.call(t, fmt.Sprintf("POST /api/tasks/%d/actions", id), `{"action": "`+action+`"}`)
		assert.Equal(t, http.StatusForbidden, status, body)

		// Beside the owner's cookie a token still decides who asks.
		r := f.request(t, fmt.Sprintf("POST /api/tasks/%d/actions", id), `{"action": "`+action+`"}`)
		r.Header.Set("Authorization", "Bearer "+f.token)
		r.AddCookie(f.login(t))
		r.Header.Set("X-CAVU-CSRF", "1")
		resp, body := send(t, r)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, body)
	}

	v := object(t, f.get(t, fmt.Sprintf("/api/tasks/%d", id)))
	assert.Equal(t, "flagged", v["issue"].(map[string]any)["screen"], "no decision was recorded") //nolint:forcetypeassert // an object

	status, body = f.asOwner(t, f.login(t), fmt.Sprintf("POST /api/tasks/%d/actions", id), `{"action": "approve"}`)
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, "approved", object(t, body)["issue"].(map[string]any)["screen"]) //nolint:forcetypeassert // an object

	// A token keeps every other action.
	status, body = f.call(t, fmt.Sprintf("POST /api/tasks/%d/actions", id), `{"action": "start"}`)
	assert.Equal(t, http.StatusOK, status, body)
}

// projectRow reads the project as stored.
func (f *fixture) projectRow(t *testing.T, id int64) store.Project {
	t.Helper()

	p, err := f.store.Project(t.Context(), id)
	require.NoError(t, err)

	return p
}
