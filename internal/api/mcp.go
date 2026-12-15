package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mhersson/cavu/internal/engine"
)

// taskRef names a task.
type taskRef struct {
	ID int64 `json:"id" jsonschema:"the task's id"`
}

// batchRef names a batch.
type batchRef struct {
	ID int64 `json:"id" jsonschema:"the batch's id"`
}

// taskQuery narrows a list of tasks.
type taskQuery struct {
	Project  string        `json:"project,omitempty" jsonschema:"keep the tasks of the project with this name"`
	Status   engine.Status `json:"status,omitempty" jsonschema:"keep the tasks with one status or with any of several separated by commas: draft, queued, running, blocked, in_review, done or cancelled"`
	NeedsYou bool          `json:"needs_you,omitempty" jsonschema:"keep only the tasks that need a person"`
}

// taskChange is the id of a task and the fields to change.
type taskChange struct {
	taskRef
	taskEdit
}

// taskAnswer answers the question a task stopped on.
type taskAnswer struct {
	ID     int64  `json:"id" jsonschema:"the task's id"`
	Answer string `json:"answer" jsonschema:"the answer to the task's questions"`
}

type projectList struct {
	Projects []projectItem `json:"projects"`
}

type projectItem struct {
	Name       string `json:"name"`
	RepoURL    string `json:"repo_url"`
	BaseBranch string `json:"base_branch"`
	Runnable   bool   `json:"runnable"`
}

// tools returns the handler of the MCP tools. It is stateless, so it keeps no
// session between requests, and answers in JSON. Each tool calls what the
// matching REST handler calls, and gives a task or a batch as REST gives it.
func (s *server) tools() http.Handler {
	// The SDK's defaults advertise listChanged and logging, which makes a current
	// client open a stream that lasts its whole connection. The list never changes.
	srv := mcp.NewServer(&mcp.Implementation{Name: "cavu", Version: s.Version},
		&mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}})

	srv.AddReceivingMiddleware(listInputTypes)

	addTool(srv, "create_task", "Create a draft task in a project; with start, start it as well. The agent starts from the project's base branch, or in a batch from the commit the task before it verified, never from the caller's working tree or unpushed commits. The title and body appear in the pull request CAVU opens; a batch's pull request holds the title alone.",
		func(ctx context.Context, in newTask) (engine.View, error) {
			id, err := s.addTask(ctx, in, "mcp")
			if err != nil {
				return engine.View{}, err
			}

			return s.Loop.View(ctx, id, s.Waiting)
		})
	addTool(srv, "get_task", "Show a task: its status, its open stop and the action that clears it, its questions, its change, its review and its budget.",
		func(ctx context.Context, in taskRef) (engine.View, error) { return s.Loop.View(ctx, in.ID, s.Waiting) })
	addTool(srv, "list_tasks", "List the tasks, oldest first; a project, a status and needs_you, when given, narrow the list.",
		func(ctx context.Context, in taskQuery) (taskList, error) {
			return s.listTasks(ctx, in, engine.ListQuery{})
		})
	addTool(srv, "edit_task", "Edit a draft task's title, body or dependencies, or remove its images, before it is started; a draft in a batch takes no dependencies. A field left out keeps its value.",
		func(ctx context.Context, in taskChange) (engine.View, error) {
			if err := s.edit(ctx, in.ID, in.taskEdit); err != nil {
				return engine.View{}, err
			}

			return s.Loop.View(ctx, in.ID, s.Waiting)
		})
	addTool(srv, "run_task", "Start a draft task, or retry a stopped one; a task stopped on a question needs an answer instead. A draft in a batch starts with its batch: run_batch starts a draft batch, and a started one starts the task in its turn.",
		s.runTask)
	addTool(srv, "cancel_task", "Cancel a task. A task of a batch that has started is refused: an agent can cancel the whole batch with cancel_batch, and taking the task out, skipping it or finishing the batch early is a person's.",
		func(ctx context.Context, in taskRef) (engine.View, error) { return s.perform(ctx, in.ID, "cancel", "") })
	addTool(srv, "answer_task", "Answer the questions a task stopped on; any other task is refused.",
		s.answerTask)
	addTool(srv, "list_projects", "List the projects, and whether each is runnable: whether its tasks may start.",
		s.listProjects)
	addTool(srv, "create_batch", "Make a batch of draft tasks of one project, each filed with create_task first and with no depends_on: CAVU runs them one at a time in the order given, each from the commit the one before it verified, into one pull request named after the batch. With start, start it as well, which its project must allow by publishing its changes. An agent cannot reorder a batch, skip a task, finish a batch early or delete one; cancel_task on a task of a batch that has not started takes it out as it cancels it.",
		func(ctx context.Context, in newBatch) (engine.BatchView, error) {
			id, err := s.addBatch(ctx, in)
			if err != nil {
				return engine.BatchView{}, err
			}

			return s.Loop.BatchView(ctx, id, s.Waiting)
		})
	addTool(srv, "get_batch", "Show a batch: its status, its tasks in order with each one's mark, what it needs of a person and on which task, and its pull request.",
		func(ctx context.Context, in batchRef) (engine.BatchView, error) {
			return s.Loop.BatchView(ctx, in.ID, s.Waiting)
		})
	addTool(srv, "run_batch", "Start a draft batch, whose tasks CAVU then starts one at a time. A task of the batch that stopped is retried with run_task, or answered with answer_task.",
		func(ctx context.Context, in batchRef) (engine.BatchView, error) {
			return s.actOnBatchNow(ctx, in, s.Loop.StartBatch)
		})
	addTool(srv, "cancel_batch", "Cancel a batch that has started: every task of it that started is cancelled, a running one stopped, and the others are plain drafts again. Its pull request stays open, no longer watched.",
		func(ctx context.Context, in batchRef) (engine.BatchView, error) {
			return s.actOnBatchNow(ctx, in, s.Loop.CancelBatch)
		})

	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: maxBody,
		// A page holds no bearer token, which defeats DNS rebinding; the protection would
		// refuse a TLS proxy on this host, which forwards its public Host to 127.0.0.1.
		DisableLocalhostProtection: true,
	})
}

// A type list can prevent a client from loading any tool. Change only the
// listing because the SDK uses the registered schemas to validate calls.
func listInputTypes(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)

		list, ok := res.(*mcp.ListToolsResult)
		if err != nil || !ok {
			return res, err
		}

		// The SDK gives each list its own slice but shares the tools across requests.
		for i, tool := range list.Tools {
			if schema, ok := tool.InputSchema.(*jsonschema.Schema); ok {
				input := schema.CloneSchemas()
				dropNull(input)

				listed := *tool
				listed.InputSchema = input
				list.Tools[i] = &listed
			}
		}

		return list, nil
	}
}

// The SDK infers a pair of null and one concrete type for pointers and slices.
// CloneSchemas shares the Types slice, so never edit its elements in place.
func dropNull(s *jsonschema.Schema) {
	if s == nil {
		return
	}

	if len(s.Types) == 2 {
		if i := slices.Index(s.Types, "null"); i >= 0 {
			s.Type, s.Types = s.Types[1-i], nil
		}
	}

	for _, p := range s.Properties {
		dropNull(p)
	}

	dropNull(s.Items)
	dropNull(s.AdditionalProperties)
}

// addTool adds the tool that do serves. The SDK gives do's error to the client
// as a result marked as an error, so it is first cut to the line REST answers.
func addTool[In, Out any](srv *mcp.Server, name, description string, do func(context.Context, In) (Out, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
			out, err := do(ctx, in)
			if err != nil {
				_, line := classify(ctx, "/mcp "+name, err)
				err = errors.New(line)
			}

			return nil, out, err
		})
}

// runTask records a start for a task with no open stop, which the engine
// refuses for a cancelled task and leaves alone for a started one, and else a
// retry. A retry would leave a question unanswered, so that stop is refused.
func (s *server) runTask(ctx context.Context, in taskRef) (engine.View, error) {
	v, err := s.Loop.View(ctx, in.ID, s.Waiting)
	if err != nil {
		return engine.View{}, err
	}

	action := "start"

	if v.Stop != nil {
		if v.Stop.Action == engine.ClearAnswer {
			return engine.View{}, &apiError{http.StatusBadRequest, fmt.Sprintf(
				"task %d stopped on a question and needs an answer: the tool answer_task, the action answer of POST /api/tasks/%d/actions, or cavu task answer %d",
				in.ID, in.ID, in.ID)}
		}

		action = "retry"
	}

	return s.perform(ctx, in.ID, action, "")
}

// actOnBatchNow records act on the batch from the version it has now, since an
// agent holds none, and answers with the batch.
func (s *server) actOnBatchNow(ctx context.Context, in batchRef, act func(context.Context, int64, int64) error) (engine.BatchView, error) {
	b, err := s.Store.Batch(ctx, in.ID)
	if err != nil {
		return engine.BatchView{}, err
	}

	if err := s.nudged(act(ctx, in.ID, b.Version)); err != nil {
		return engine.BatchView{}, err
	}

	return s.Loop.BatchView(ctx, in.ID, s.Waiting)
}

// answerTask answers the open question of a task. The engine refuses a task with
// none too; this line names the stop it has, which the engine's does not.
func (s *server) answerTask(ctx context.Context, in taskAnswer) (engine.View, error) {
	v, err := s.Loop.View(ctx, in.ID, s.Waiting)
	if err != nil {
		return engine.View{}, err
	}

	if v.Stop == nil || v.Stop.Action != engine.ClearAnswer {
		have := "no open stop"
		if v.Stop != nil {
			have = "the open stop " + v.Stop.Reason
		}

		return engine.View{}, &apiError{http.StatusBadRequest, fmt.Sprintf("task %d has %s, not a question to answer", in.ID, have)}
	}

	return s.perform(ctx, in.ID, "answer", in.Answer)
}

func (s *server) listProjects(ctx context.Context, _ struct{}) (projectList, error) {
	ps, err := s.Store.Projects(ctx)
	if err != nil {
		return projectList{}, err
	}

	l := projectList{Projects: make([]projectItem, len(ps))}
	for i, p := range ps {
		l.Projects[i] = projectItem{p.Name, p.RepoURL, p.BaseBranch, engine.Runnable(p)}
	}

	return l, nil
}
