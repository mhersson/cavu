package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/proc"
)

const rpcTimeout = 30 * time.Second

var (
	errProtocol    = errors.New("unexpected Codex app-server message, check the sandbox version and saved session")
	errStop        = errors.New("the Codex app-server may still be running, remove the task container before retrying")
	errInteractive = errors.New("the Codex app-server requested an interactive operation, check the project settings and task instructions")
)

type object = map[string]any

type message struct {
	ID             json.RawMessage
	Method         string
	Result, Params json.RawMessage
	Error          *struct {
		Code    int
		Message string
	}
}

// A large prompt may fill the pipe. On timeout shutdown stops the process
// group before joining the writer, and no second write is attempted.
func (r *session) send(ctx context.Context, v object) error {
	b, err := json.Marshal(v)
	if err != nil || len(b) > requestLimit || r.writing != nil {
		return errors.New("cannot encode the Codex request, check the prompt size")
	}

	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	done := make(chan bool, 1)
	r.writing = done

	go func() {
		n, err := r.p.Stdin().Write(append(b, '\n'))
		done <- err == nil && n == len(b)+1
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case ok := <-done:
		r.writing = nil

		if !ok {
			return errors.New("cannot write to the Codex app-server, check the sandbox process")
		}

		return nil
	}
}

func (r *session) read(ctx context.Context) (message, error) {
	var m message

	select {
	case <-ctx.Done():
		return m, ctx.Err()
	case line, ok := <-r.p.Lines():
		if !ok {
			return m, errors.New("the Codex app-server exited without a result, check the sandbox and retry")
		}

		if len(line) > requestLimit || json.Unmarshal(line, &m) != nil {
			return m, errProtocol
		}
	}

	if m.Method != "" {
		if m.Result != nil || m.Error != nil {
			return m, errProtocol
		}

		if m.ID != nil {
			if _, err := strconv.ParseInt(string(m.ID), 10, 64); len(m.ID) > 256 || (err != nil && m.ID[0] != '"') {
				return m, errProtocol
			}

			_ = r.send(ctx, object{"id": m.ID, "error": object{"code": -32601, "message": "No interactive requests"}})

			return m, errInteractive
		}

		if len(m.Params) == 0 || m.Params[0] != '{' {
			return m, errProtocol
		}
	} else if m.ID == nil || (m.Error == nil) == (m.Result == nil) || m.Params != nil {
		return m, errProtocol
	}

	return m, nil
}

func (r *session) call(ctx context.Context, method string, params object, reply any) error {
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()

	r.seq++
	if err := r.send(ctx, object{"id": r.seq, "method": method, "params": params}); err != nil {
		return err
	}

	left := requestLimit

	for range 256 {
		m, err := r.read(ctx)
		if err != nil {
			return err
		}

		if m.Method != "" {
			// A fast turn may finish before its start response supplies the id.
			if method == "turn/start" {
				left -= len(m.Params) + len(m.Method)
				if left < 0 {
					return errProtocol
				}

				r.pending = append(r.pending, m)
			} else if m.Method == "error" {
				return errProtocol
			}

			continue
		}

		if string(m.ID) != strconv.Itoa(r.seq) {
			return errProtocol
		}

		if m.Error != nil {
			if method == "thread/resume" && m.Error.Code == -32600 && m.Error.Message == "no rollout found for thread id "+r.thread {
				r.res.Reason = driver.ReasonResumeRefused

				return errors.New("the Codex app-server cannot find the saved thread")
			}

			if method == "turn/start" && m.Error.Code == -32602 {
				r.res.Reason = driver.ReasonUnsupported

				if len(r.spec.Images) > 0 {
					return errImage
				}
			}

			return fmt.Errorf("the Codex app-server refused %s, check the model and saved session", method)
		}

		if m.Result[0] != '{' || json.Unmarshal(m.Result, reply) != nil {
			return errProtocol
		}

		return nil
	}

	return errProtocol
}

func (r *session) next(ctx context.Context) (message, error) {
	if len(r.pending) > 0 {
		m := r.pending[0]
		r.pending[0] = message{}
		r.pending = r.pending[1:]

		return m, nil
	}

	return r.read(ctx)
}

func (r *session) shutdown(ctx context.Context, outcome error) error {
	if ctx.Err() != nil && r.turn != "" && r.writing == nil {
		interrupt, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = r.call(interrupt, "turn/interrupt", object{"threadId": r.thread, "turnId": r.turn}, &struct{}{})

		cancel()
	}

	if r.writing == nil && (outcome == nil || errors.Is(outcome, errInteractive) || r.res.Reason == driver.ReasonResumeRefused) {
		exit, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = r.p.Stdin().Close()
		code, err := proc.Wait(exit, r.p)

		cancel()

		if err == nil && code == 0 {
			return nil
		}
	}

	stopErr := r.p.Stop(time.Second)
	_ = r.p.Stdin().Close()

	if r.writing != nil {
		<-r.writing
	}

	_, _ = r.p.Wait()

	if stopErr != nil {
		return errStop
	}

	return errors.New("the Codex app-server did not exit cleanly, check the sandbox and retry")
}
