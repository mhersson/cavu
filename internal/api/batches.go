package api

import (
	"context"
	"fmt"
	"net/http"

	"github.com/mhersson/cavu/internal/engine"
)

// batchList is a list of batches as the API shows it.
type batchList struct {
	Batches []engine.BatchRow `json:"batches"`
}

// errNoVersion refuses a write to a batch that does not say which version it read.
var errNoVersion = &apiError{http.StatusBadRequest, "version is required: the batch's version as it was read"}

func (s *server) batches(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()

	limit, err := number("limit", q.Get("limit"))
	if err != nil {
		return err
	}

	bq := engine.BatchQuery{Limit: int(limit)}

	if bq.Newest, err = newestFirst(q.Get("order")); err != nil {
		return err
	}

	if name := q.Get("project"); name != "" {
		if bq.ProjectID, err = s.projectNamed(r.Context(), name); err != nil {
			return err
		}
	}

	if bq.Statuses, err = statusList(q.Get("status")); err != nil {
		return err
	}

	rows, err := s.Loop.Batches(r.Context(), bq, s.Waiting)
	if err != nil {
		return err
	}

	reply(w, http.StatusOK, batchList{Batches: rows})

	return nil
}

// newBatch is what a request gives a new batch, over REST and MCP.
type newBatch struct {
	Project string  `json:"project" jsonschema:"the name of the batch's project"`
	Name    string  `json:"name" jsonschema:"one line of at most 200 characters, the title of the batch's pull request, whose branch is named after it"`
	Tasks   []int64 `json:"tasks" jsonschema:"the ids of the project's draft tasks, in the order they run"`
	Start   bool    `json:"start,omitempty" jsonschema:"start the batch as well, which its project must allow by publishing its changes"`
}

func (s *server) createBatch(w http.ResponseWriter, r *http.Request) error {
	var in newBatch
	if err := decode(w, r, &in); err != nil {
		return err
	}

	id, err := s.addBatch(r.Context(), in)
	if err != nil {
		return err
	}

	return s.replyBatch(w, r, id, http.StatusCreated)
}

// addBatch makes the batch, and starts it in the same write when in asks.
func (s *server) addBatch(ctx context.Context, in newBatch) (int64, error) {
	project, err := s.projectNamed(ctx, in.Project)
	if err != nil {
		return 0, err
	}

	b, err := s.Loop.CreateBatch(ctx, project, in.Name, in.Tasks, in.Start)
	if err != nil {
		return 0, err
	}

	if in.Start {
		s.Nudge()
	}

	return b.ID, nil
}

func (s *server) batch(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}

	return s.replyBatch(w, r, id, http.StatusOK)
}

func (s *server) editBatch(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Version *int64   `json:"version"`
		Name    *string  `json:"name"`
		Tasks   *[]int64 `json:"tasks"`
	}

	if err := decode(w, r, &in); err != nil {
		return err
	}

	id, err := pathID(r)
	if err != nil {
		return err
	}

	if in.Version == nil {
		return errNoVersion
	}

	if err := s.Loop.EditBatch(r.Context(), id, *in.Version, engine.BatchEdit{Name: in.Name, Tasks: in.Tasks}); err != nil {
		return err
	}

	return s.replyBatch(w, r, id, http.StatusOK)
}

// actOnBatch records a person's action on the batch, from the version they
// read, through the engine, which refuses one the batch's state makes
// meaningless. A delete answers nothing; the others the batch as it is then.
func (s *server) actOnBatch(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Action  string `json:"action"`
		Version *int64 `json:"version"`
	}

	if err := decode(w, r, &in); err != nil {
		return err
	}

	id, err := pathID(r)
	if err != nil {
		return err
	}

	if in.Version == nil {
		return errNoVersion
	}

	var act func(context.Context, int64, int64) error

	switch in.Action {
	case "start":
		act = s.Loop.StartBatch
	case "skip":
		act = s.Loop.SkipBatchTask
	case "finish":
		act = s.Loop.FinishBatch
	case "cancel":
		act = s.Loop.CancelBatch
	case "delete":
		if err := s.Loop.DeleteBatch(r.Context(), id, *in.Version); err != nil {
			return err
		}

		w.WriteHeader(http.StatusNoContent)

		return nil
	default:
		return &apiError{http.StatusBadRequest, fmt.Sprintf("action %q: want start, skip, finish, cancel or delete", in.Action)}
	}

	if err := s.nudged(act(r.Context(), id, *in.Version)); err != nil {
		return err
	}

	return s.replyBatch(w, r, id, http.StatusOK)
}

// nudged nudges the scheduler after a batch's action that err did not refuse:
// the engine leaves it to the caller, and without it the next task's start
// and the cut of a running session wait for the scheduler's tick.
func (s *server) nudged(err error) error {
	if err == nil {
		s.Nudge()
	}

	return err
}

// replyBatch answers with the batch as it is now.
func (s *server) replyBatch(w http.ResponseWriter, r *http.Request, id int64, status int) error {
	v, err := s.Loop.BatchView(r.Context(), id, s.Waiting)
	if err != nil {
		return err
	}

	reply(w, status, v)

	return nil
}
