package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/sandbox"
)

const (
	ScreenHelper      = "screen-helper"
	screenAnswerLimit = 64 << 10
	screenTimeout     = 10 * time.Minute
)

var errScreen = errors.New("the Codex screen returned no complete tool-free answer, retry or review the issue manually")

// Only this subset of a spec crosses the private stdin pipe. The helper
// never opens a thread, reads configuration or starts a tool.
type screenRequest struct {
	Version, StandIn, Model, Effort, Instructions, Prompt string
	Images                                                []driver.Image
}

func screen(ctx context.Context, t proc.Target, s driver.Spec, sink func(driver.Event)) (driver.Result, error) {
	if s.Auth.BaseURL != sandbox.BridgeURL || !standInPattern.MatchString(s.Auth.Token) {
		return driver.Result{}, errors.New("codex: missing inference bridge or stand-in")
	}

	data, err := json.Marshal(screenRequest{
		Version: Version, StandIn: s.Auth.Token, Model: s.Model, Effort: s.Effort,
		Instructions: s.Instructions, Prompt: s.Prompt, Images: s.Images,
	})
	if err != nil || len(data) > requestLimit {
		return driver.Result{}, errors.New("codex: reduce the size of the screen prompt and images")
	}

	ctx, cancel := context.WithTimeout(ctx, screenTimeout)
	defer cancel()

	out := proc.NewBuffer(screenAnswerLimit)
	cmd := proc.Command{Argv: []string{"/usr/local/bin/cavu", ScreenHelper}, Dir: "/tmp", Stdout: out}

	res := driver.Result{SessionID: s.SessionID, IsError: true, CostMissing: true}

	var code int

	p, err := t.Start(ctx, cmd)
	if err != nil && ctx.Err() == nil {
		return driver.Result{}, errors.New("codex: cannot start the issue screen, check the runtime and rebuild the sandbox image")
	}

	if err == nil {
		sink(driver.Event{Kind: driver.KindStarted, Model: s.Model, SessionID: s.SessionID, Version: Version})

		sent := make(chan bool, 1)

		go func() {
			n, err := p.Stdin().Write(data)
			_ = p.Stdin().Close()

			sent <- err == nil && n == len(data)
		}()

		code, err = proc.Wait(ctx, p)

		if sentAll := <-sent; ctx.Err() == nil && (err != nil || !sentAll) {
			return driver.Result{}, errors.New("codex: cannot communicate with the issue screen, check the sandbox runtime")
		}
	}

	switch {
	case ctx.Err() != nil:
		res.Reason = driver.ReasonInterrupted
	case err != nil || code != 0 || out.Dropped() || len(out.Bytes()) == 0:
		res.Reason, res.Detail = driver.ReasonCrashed, errScreen.Error()
	default:
		res.Reason, res.IsError, res.Text = driver.ReasonDone, false, string(out.Bytes())
	}

	return res, nil
}

// ServeScreen runs only inside the isolated screen container. A fresh
// RoundTrip to the bridge cannot follow redirects, retry or use a host proxy.
func ServeScreen(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	return serveScreen(ctx, stdin, stdout, &http.Transport{
		DisableKeepAlives: true, DisableCompression: true,
		MaxResponseHeaderBytes: 64 << 10, ResponseHeaderTimeout: 2 * time.Minute,
	})
}

func serveScreen(ctx context.Context, stdin io.Reader, stdout io.Writer, transport http.RoundTripper) error {
	ctx, cancel := context.WithTimeout(ctx, screenTimeout)
	defer cancel()

	var s screenRequest

	data, err := io.ReadAll(io.LimitReader(stdin, requestLimit+1))
	if err != nil || len(data) > requestLimit || json.Unmarshal(data, &s) != nil ||
		s.Version != Version || !standInPattern.MatchString(s.StandIn) || s.Model == "" || s.Instructions == "" || s.Prompt == "" {
		return errScreen
	}

	content := make([]object, 0, len(s.Images)+1)
	for _, i := range s.Images {
		content = append(content, object{"type": "input_image", "image_url": imageURL(i)})
	}

	content = append(content, object{"type": "input_text", "text": s.Prompt})

	body := object{
		"model": s.Model, "store": false, "stream": true, "tool_choice": "none",
		"input": []object{
			{"type": "message", "role": "developer", "content": []object{{"type": "input_text", "text": s.Instructions}}},
			{"type": "message", "role": "user", "content": content},
		},
	}
	if s.Effort != "" {
		body["reasoning"] = object{"effort": s.Effort}
	}

	payload, err := json.Marshal(body)
	if err != nil || len(payload) > requestLimit || ctx.Err() != nil {
		return errScreen
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sandbox.BridgeURL+"/v1/responses", bytes.NewReader(payload))
	if err != nil {
		return errScreen
	}

	req.Header.Set("Authorization", "Bearer "+s.StandIn)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")

	res, err := transport.RoundTrip(req)
	if err != nil {
		return errScreen
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		return errScreen
	}

	answer := screenAnswer(res.Body)
	if ctx.Err() != nil || strings.TrimSpace(answer) == "" || strings.Contains(answer, s.StandIn) {
		return errScreen
	}

	if n, err := io.WriteString(stdout, answer); err != nil || n != len(answer) {
		return errScreen
	}

	return nil
}
