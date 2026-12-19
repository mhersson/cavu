package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/mhersson/cavu/internal/driver"
)

var errImage = errors.New("the Codex app-server rejected the turn, check the images and select a model that accepts them")

type turn struct {
	ID, Status, ItemsView string
	Items                 []item
	Error                 *turnError
}

type item struct {
	Type, ID, ClientID, Status string
	Text, Phase, Delivery      string
	Questions                  []json.RawMessage
	Moderation                 struct{ Moderated bool }
	Command, Path, Query       string
	ExitCode                   *int
	Changes                    []struct{ Path string }
}

type turnError struct{ CodexErrorInfo json.RawMessage }

type tokens struct {
	InputTokens, OutputTokens, CachedInputTokens, CacheWriteInputTokens, TotalTokens int64
}

type window struct {
	ResetsAt, WindowDurationMins, UsedPercent int64
}

func (r *session) notify(m message) (bool, error) {
	if m.Method == "" {
		return false, errProtocol
	}

	var p struct {
		ThreadID, TurnID string
		Item             item
		Turn             turn
		TokenUsage       struct{ Last, Total tokens }
		RateLimits       struct{ Primary, Secondary *window }
		Error            *turnError
		WillRetry        bool
	}

	switch m.Method {
	case "turn/completed", "item/started", "item/completed", "thread/tokenUsage/updated", "account/rateLimits/updated", "error":
		if json.Unmarshal(m.Params, &p) != nil {
			return false, errProtocol
		}
	default:
		return false, nil
	}

	if m.Method == "account/rateLimits/updated" {
		r.rateLimit(p.RateLimits.Primary)
		r.rateLimit(p.RateLimits.Secondary)

		return false, nil
	}

	if m.Method == "turn/completed" {
		p.TurnID = p.Turn.ID
	}

	if p.ThreadID == "" || p.TurnID == "" {
		return false, errProtocol
	}

	if p.ThreadID != r.thread || p.TurnID != r.turn {
		return false, nil
	}

	switch m.Method {
	case "turn/completed":
		r.turn = ""
		if p.Turn.Status == "interrupted" {
			r.res.Reason = driver.ReasonInterrupted

			return true, errors.New("the Codex turn was interrupted, inspect the workspace before continuing")
		}

		if p.Turn.Status != "completed" || p.Turn.Error != nil {
			return true, r.failed(p.Turn.Error)
		}

		return true, r.validateAnswer()
	case "item/started", "item/completed":
		return false, r.handleItem(p.Item, m.Method == "item/completed")
	case "thread/tokenUsage/updated":
		return false, r.usage(p.TokenUsage.Total.TotalTokens, p.TokenUsage.Last)
	case "error":
		if !p.WillRetry {
			return false, r.failed(p.Error)
		}

		r.retries++
		r.sink(driver.Event{Kind: driver.KindRetry, Retry: &driver.Retry{Attempt: r.retries, Kind: "inference"}})
	}

	return false, nil
}

func (r *session) failed(e *turnError) error {
	var kind string
	if e != nil {
		_ = json.Unmarshal(e.CodexErrorInfo, &kind)
	}

	switch kind {
	case "unauthorized":
		r.res.Reason = driver.ReasonRestricted

		return ErrReconnect
	case "usageLimitExceeded":
		r.res.Reason = driver.ReasonUsageLimit

		return errors.New("the Codex usage limit was reached, retry after it resets")
	case "serverOverloaded", "internalServerError", "rateLimitExceeded":
		r.res.Reason = driver.ReasonEndpointFailed

		return errors.New("the Codex service is unavailable, retry later")
	case "modelNotFound":
		r.res.Reason = driver.ReasonUnsupported

		return errors.New("the selected Codex model is unavailable, check its name and account access")
	case "badRequest":
		r.res.Reason = driver.ReasonUnsupported
		if len(r.spec.Images) > 0 {
			return errImage
		}
	}

	return errors.New("the Codex app-server did not complete the turn, check the selected model and task")
}

// Only complete items reach the runner, which masks secrets before clipping.
// The pin can omit phase, so hold the last such message until turn completion.
func (r *session) agentMessage(i item, live bool) error {
	if len(i.Questions) > 0 || i.Moderation.Moderated {
		return errInteractive
	}

	if i.ID == "" || len(i.Text) > eventLimit {
		return errProtocol
	}

	if i.Phase == "commentary" || i.Phase == "partial_answer" || i.Delivery == "async" {
		r.answer = ""
		if live && i.Text != "" {
			r.sink(driver.Event{Kind: driver.KindText, Text: i.Text})
		}

		return nil
	}

	if i.Phase != "" && i.Phase != "final_answer" {
		return errProtocol
	}

	r.answer = i.Text

	return nil
}

func (r *session) validateAnswer() error {
	if !validOutput(r.spec.OutputSchema, r.schema, json.RawMessage(r.answer)) {
		return errors.New("the Codex app-server returned no valid structured answer, check model support for the output schema")
	}

	return nil
}

func (r *session) handleItem(i item, complete bool) error {
	if i.ID == "" || len(i.ID) > 256 || i.Type == "" || len(i.Type) > 128 || len(r.items) >= 65536 {
		return errProtocol
	}

	if r.items == nil {
		r.items = map[string]string{}
	}

	name, seen := r.items[i.ID]
	if seen && (!complete || name != i.Type) {
		return errProtocol
	}

	if complete {
		r.items[i.ID] = ""
	} else {
		r.items[i.ID] = i.Type
	}

	// A phase-less message followed by another item was progress.
	if !seen && r.answer != "" {
		r.sink(driver.Event{Kind: driver.KindText, Text: r.answer})
		r.answer = ""
	}

	var args object

	switch i.Type {
	case "agentMessage":
		if complete {
			return r.agentMessage(i, true)
		}

		return nil
	case "userMessage":
		if i.ClientID != "" && i.ClientID != r.spec.MessageID {
			return errProtocol
		}

		return nil
	case "commandExecution":
		args = object{"command": i.Command}
	case "fileChange":
		args = object{"changes": i.Changes}
	case "webSearch":
		args = object{"query": i.Query}
	case "imageView":
		args = object{"path": i.Path}
	case "mcpToolCall", "dynamicToolCall", "collabAgentToolCall", "imageGeneration":
		return errInteractive
	default:
		return nil
	}

	if !seen {
		input, err := json.Marshal(args)
		if err != nil || len(input) > eventLimit {
			return errProtocol
		}

		r.sink(driver.Event{Kind: driver.KindToolUse, ToolID: i.ID, ToolName: i.Type, ToolInput: input})
	}

	if complete {
		failed := i.Status == "failed" || i.Status == "declined" || (i.ExitCode != nil && *i.ExitCode != 0)
		r.sink(driver.Event{Kind: driver.KindToolResult, ToolID: i.ID, ToolError: failed})
	}

	return nil
}

func (r *session) usage(total int64, last tokens) error {
	if total == r.total {
		return nil
	}

	if total < 0 || last.InputTokens < last.CachedInputTokens || last.CachedInputTokens < 0 || last.OutputTokens < 0 || last.CacheWriteInputTokens < 0 ||
		max(last.InputTokens, last.OutputTokens, last.CacheWriteInputTokens) > 1<<40 {
		return errProtocol
	}

	r.total = total

	u := driver.Usage{Model: r.spec.Model, Input: last.InputTokens - last.CachedInputTokens, Output: last.OutputTokens, CacheRead: last.CachedInputTokens, CacheWrite: last.CacheWriteInputTokens}
	if len(r.res.Usage) == 0 {
		r.res.Usage = []driver.Usage{{Model: r.spec.Model}}
	}

	sum := &r.res.Usage[0]
	sum.Input += u.Input
	sum.Output += u.Output
	sum.CacheRead += u.CacheRead
	sum.CacheWrite += u.CacheWrite

	r.sink(driver.Event{Kind: driver.KindUsage, Usage: &u})

	return nil
}

func (r *session) rateLimit(w *window) {
	if w == nil {
		return
	}

	rl := &driver.RateLimit{Status: "allowed", Window: fmt.Sprintf("%dm", w.WindowDurationMins)}
	switch w.WindowDurationMins {
	case 300:
		rl.Window = "five_hour"
	case 10080:
		rl.Window = "seven_day"
	}

	if w.UsedPercent >= 100 {
		rl.Status = "rejected"
	}

	if w.ResetsAt > 0 && w.ResetsAt <= 253402300799 {
		rl.ResetsAt = time.Unix(w.ResetsAt, 0).UTC()
	}

	r.res.RateLimit = rl
	r.sink(driver.Event{Kind: driver.KindRateLimit, RateLimit: rl})
}
