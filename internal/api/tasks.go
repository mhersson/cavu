package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
)

// statuses is the status scale a list filters on.
var statuses = []engine.Status{
	engine.StatusDraft, engine.StatusQueued, engine.StatusRunning, engine.StatusBlocked,
	engine.StatusInReview, engine.StatusDone, engine.StatusCancelled,
}

// taskList is a list of tasks as the API shows it.
type taskList struct {
	Tasks []engine.Row `json:"tasks"`
}

func (s *server) tasks(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	in := taskQuery{Project: q.Get("project"), Status: engine.Status(q.Get("status"))}

	var err error
	if in.NeedsYou, err = boolean("needs_you", q.Get("needs_you"), false); err != nil {
		return err
	}

	limit, err := number("limit", q.Get("limit"))
	if err != nil {
		return err
	}

	lq := engine.ListQuery{Limit: int(limit)}

	if lq.Newest, err = newestFirst(q.Get("order")); err != nil {
		return err
	}

	switch b := q.Get("batch"); b {
	case "":
	case "none":
		lq.NoBatch = true
	default:
		return &apiError{http.StatusBadRequest, fmt.Sprintf("batch %q: want none", b)}
	}

	l, err := s.listTasks(r.Context(), in, lq)
	if err != nil {
		return err
	}

	reply(w, http.StatusOK, l)

	return nil
}

// listTasks lists the tasks the query keeps, of the live project, with any of
// the statuses separated by commas, in the order and to the limit q gives.
func (s *server) listTasks(ctx context.Context, in taskQuery, q engine.ListQuery) (taskList, error) {
	q.NeedsYou = in.NeedsYou

	var err error
	if in.Project != "" {
		if q.ProjectID, err = s.projectNamed(ctx, in.Project); err != nil {
			return taskList{}, err
		}
	}

	if q.Statuses, err = statusList(string(in.Status)); err != nil {
		return taskList{}, err
	}

	rows, err := s.Loop.List(ctx, q, s.Waiting)
	if err != nil {
		return taskList{}, err
	}

	return taskList{Tasks: rows}, nil
}

// projectNamed gives the id of the live project called name; a name no project
// has is the caller's to fix.
func (s *server) projectNamed(ctx context.Context, name string) (int64, error) {
	p, err := s.Store.ProjectByName(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return 0, &apiError{http.StatusBadRequest, fmt.Sprintf("project %q does not exist", name)}
	}

	if err != nil {
		return 0, fmt.Errorf("project %q: %w", name, err)
	}

	return p.ID, nil
}

// statusList reads statuses separated by commas, none for "".
func statusList(v string) ([]engine.Status, error) {
	if v == "" {
		return nil, nil
	}

	var out []engine.Status

	for st := range strings.SplitSeq(v, ",") {
		if !slices.Contains(statuses, engine.Status(st)) {
			return nil, &apiError{http.StatusBadRequest, fmt.Sprintf("status %q: want one of %v, or several separated by commas", st, statuses)}
		}

		out = append(out, engine.Status(st))
	}

	return out, nil
}

// newTask is what a request gives a new task, over REST and MCP. The optional
// fields are omitempty, so that the schema MCP infers does not require them.
type newTask struct {
	Project   string  `json:"project" jsonschema:"the name of the task's project"`
	Title     string  `json:"title" jsonschema:"one line of at most 200 characters"`
	Body      string  `json:"body,omitempty" jsonschema:"what the task asks for, in full"`
	DependsOn []int64 `json:"depends_on,omitempty" jsonschema:"the ids of the tasks that must be done before this one runs"`
	Start     bool    `json:"start,omitempty" jsonschema:"start the task as well, which its project must allow"`
}

func (s *server) createTask(w http.ResponseWriter, r *http.Request) error {
	var in newTask
	if err := decode(w, r, &in); err != nil {
		return err
	}

	id, err := s.addTask(r.Context(), in, "api")
	if err != nil {
		return err
	}

	return s.replyTask(w, r, id, http.StatusCreated)
}

// addTask stores the task with the requester, and starts it when in asks. A
// start the project cannot take creates nothing.
func (s *server) addTask(ctx context.Context, in newTask, requester string) (int64, error) {
	project, err := s.projectNamed(ctx, in.Project)
	if err != nil {
		return 0, err
	}

	t, err := s.Loop.AddTask(ctx, store.Task{
		ProjectID: project, Title: in.Title, Body: in.Body, Requester: requester,
	}, in.DependsOn, in.Start)
	if errors.Is(err, engine.ErrNoBaseline) {
		return 0, &apiError{http.StatusBadRequest, fmt.Sprintf("%v; check the project, or waive its verify", err)}
	}

	if err != nil {
		return 0, err
	}

	if in.Start {
		s.Nudge()
	}

	return t.ID, nil
}

func (s *server) task(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}

	return s.replyTask(w, r, id, http.StatusOK)
}

// change hands over the task's exported change, as a diff or a git bundle,
// streamed from the file the export wrote.
func (s *server) change(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}

	format := r.URL.Query().Get("format")
	if format != "diff" && format != "bundle" {
		return &apiError{http.StatusBadRequest, `format is required: "diff" or "bundle"`}
	}

	v, err := s.Loop.View(r.Context(), id, nil)
	if err != nil {
		return err
	}

	if v.Change == nil {
		return &apiError{http.StatusNotFound, "the task shows no change"}
	}

	path, typ := v.Change.DiffPath, "text/x-diff"
	if format == "bundle" {
		path, typ = v.Change.BundlePath, "application/octet-stream"
	}

	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &apiError{http.StatusNotFound, "the change's file is gone"}
	}

	if err != nil {
		return err
	}

	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return err
	}

	w.Header().Set("Content-Type", typ)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="task-%d.%s"`, id, format))
	http.ServeContent(w, r, "", info.ModTime(), file)

	return nil
}

// taskEdit names the fields of a task a person may change; one left out keeps its value.
type taskEdit struct {
	Title     *string  `json:"title,omitempty" jsonschema:"the new title"`
	Body      *string  `json:"body,omitempty" jsonschema:"the new body; an empty string empties it"`
	DependsOn *[]int64 `json:"depends_on,omitempty" jsonschema:"the ids of the tasks it waits for, replacing the list; an empty list removes every dependency"`
	// Images are added only by the upload route, which takes the file as its body.
	RemoveImages *[]int64 `json:"remove_images,omitempty" jsonschema:"the ids of the task's images to remove"`
}

func (s *server) editTask(w http.ResponseWriter, r *http.Request) error {
	var in taskEdit

	if err := decode(w, r, &in); err != nil {
		return err
	}

	id, err := pathID(r)
	if err != nil {
		return err
	}

	if err := s.edit(r.Context(), id, in); err != nil {
		return err
	}

	return s.replyTask(w, r, id, http.StatusOK)
}

// edit changes only the fields that `in` sets and removes the images it names,
// all in one write or none. A field it leaves out stays nil, so the store keeps
// the value stored when the edit commits.
func (s *server) edit(ctx context.Context, id int64, in taskEdit) error {
	e := store.TaskEdit{Title: in.Title, Body: in.Body, DependsOn: in.DependsOn}
	set(&e.RemoveImages, in.RemoveImages)

	return engine.EditTask(ctx, s.Loop.Store, id, e)
}

func (s *server) act(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Action string `json:"action"`
		Text   string `json:"text"` // the answer
	}

	if err := decode(w, r, &in); err != nil {
		return err
	}

	if in.Action == "approve" || in.Action == "dismiss" {
		if err := s.owner(r); err != nil {
			return err
		}
	}

	id, err := pathID(r)
	if err != nil {
		return err
	}

	v, err := s.perform(r.Context(), id, in.Action, in.Text)
	if err != nil {
		return err
	}

	reply(w, http.StatusOK, v)

	return nil
}

// perform records a person's action, named by action, through the engine,
// which refuses one the task's state makes meaningless, and one that lost to a
// write since its read. It gives the task as it is then.
func (s *server) perform(ctx context.Context, id int64, action, text string) (engine.View, error) {
	var err error

	switch action {
	case "start":
		err = s.Loop.Start(ctx, id)
	case "answer":
		err = s.Loop.Answer(ctx, id, text)
	case "retry":
		err = s.Loop.Retry(ctx, id)
	case "cancel":
		err = s.Loop.Cancel(ctx, id)
	case "restore":
		err = s.Loop.Restore(ctx, id)
	case "done":
		err = s.Loop.Done(ctx, id)
	case "approve":
		err = s.Loop.Approve(ctx, id)
	case "dismiss":
		err = s.Loop.Dismiss(ctx, id)
	default:
		return engine.View{}, &apiError{http.StatusBadRequest, fmt.Sprintf("action %q: want start, answer, retry, cancel, restore, done, approve or dismiss", action)}
	}

	if err != nil {
		return engine.View{}, err
	}

	s.Nudge()

	return s.Loop.View(ctx, id, s.Waiting)
}

// replyTask answers with the task as it is now.
func (s *server) replyTask(w http.ResponseWriter, r *http.Request, id int64, status int) error {
	v, err := s.Loop.View(r.Context(), id, s.Waiting)
	if err != nil {
		return err
	}

	reply(w, status, v)

	return nil
}

// owner refuses a request an API token authorized: a decision on a flagged
// issue is the owner's, made signed in to the web app or with cavu task on the
// server's host, never by automation, which holds a token.
func (s *server) owner(r *http.Request) error {
	byToken, err := s.bearer(r)
	if err != nil {
		return err
	}

	if byToken {
		return &apiError{http.StatusForbidden, "approving or dismissing an issue is the owner's: sign in to the web app, or use cavu task approve or dismiss on the server's host; an API token cannot"}
	}

	return nil
}
