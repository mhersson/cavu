// Package sidecar is the program the sidecar container runs: it reads one JSON
// request, then either serves the egress proxy on a Unix socket or runs the git
// clone or push that needs the network, and reports what happens as JSON lines.
// Credentials arrive on stdin, never through the proxy socket.
package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mhersson/cavu/internal/git"
	"github.com/mhersson/cavu/internal/proxy"
)

// shutdownGrace bounds how long the proxy waits for in-flight responses.
const shutdownGrace = 3 * time.Second

// writer serialises lines: the proxy calls back from concurrent requests.
type writer struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func (w *writer) write(l Line) {
	w.mu.Lock()
	defer w.mu.Unlock()

	_ = w.enc.Encode(l)
}

// Run reads one Request from stdin and performs it, writing Lines to stdout.
// The proxy op runs until stdin closes or ctx ends. A failure writes an error
// line, with the request's secrets and URLs scrubbed, and returns that message.
func Run(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	return RunWithInference(ctx, stdin, stdout, nil, nil)
}

// RunWithInference supplies the model handler and reserved domains at
// composition. Neither an origin nor a credential comes from an HTTP caller.
func RunWithInference(ctx context.Context, stdin io.Reader, stdout io.Writer, factory proxy.InferenceFactory, blockHost func(string) bool) error {
	out := &writer{enc: json.NewEncoder(stdout)}
	dec := json.NewDecoder(stdin)

	var req Request
	if err := dec.Decode(&req); err != nil {
		return fail(out, nil, errors.New("request: not a JSON document"))
	}

	// Whatever the decoder buffered past the request still counts as stdin.
	rest := io.MultiReader(dec.Buffered(), stdin)

	var err error

	switch {
	case req.Proxy != nil:
		err = runProxy(ctx, out, rest, req.Proxy, factory, blockHost)
	case req.Clone != nil:
		err = runClone(ctx, out, req.Clone)
	case req.Push != nil:
		err = runPush(ctx, out, &req)
	default:
		err = errors.New("request: no proxy, clone or push body")
	}

	if err != nil {
		return fail(out, &req, err)
	}

	return nil
}

func fail(out *writer, req *Request, err error) error {
	msg := scrub(err.Error(), req)
	out.write(Line{Type: "error", Error: msg})

	return errors.New(msg)
}

func runProxy(ctx context.Context, out *writer, stdin io.Reader, p *ProxyRequest, factory proxy.InferenceFactory, blockHost func(string) bool) error {
	if p.Socket == "" {
		return errors.New("proxy: socket required")
	}

	cfg := proxy.Config{
		AllowHosts: p.AllowHosts,
		Model:      p.Model,
		Budget:     p.Budget,
		OnDenied:   func(host string) { out.write(Line{Type: "denied", Host: host}) },
		OnUsage:    func(u proxy.Usage) { out.write(Line{Type: "usage", Usage: &u}) },
		OnBudget:   func(reason string) { out.write(Line{Type: "budget", Error: reason}) },
	}

	if p.Guarded || p.Inference != nil {
		if blockHost == nil {
			return errors.New("proxy: reserved model hosts required")
		}

		cfg.BlockHost = blockHost
	}

	var (
		gate   *control
		revoke context.CancelFunc
		err    error
	)

	if policy := p.Inference; policy != nil {
		if factory == nil || policy.ID == "" || len(policy.ID) > 256 || !time.Now().Before(policy.Deadline) {
			return errors.New("proxy: missing or expired invocation")
		}

		ctx, revoke = context.WithDeadline(ctx, policy.Deadline)
		defer revoke()

		gate = &control{policy: *policy, out: out, done: ctx.Done(), revoke: revoke}

		cfg.Inference, err = factory(*policy, gate.authorize, cfg.OnUsage, func(reason string, d proxy.Diagnostic) {
			out.write(InferenceFailure(reason, &d))
		})
		if err != nil || cfg.Inference == nil {
			return errors.New("proxy: invalid inference policy")
		}
	}

	h, err := proxy.New(cfg)
	if err != nil {
		return fmt.Errorf("proxy: %w", err)
	}

	// The hand-off volume outlives a container restart, so a socket may be left over.
	if err := os.Remove(p.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("proxy: replace the socket: %w", err)
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", p.Socket)
	if err != nil {
		return fmt.Errorf("proxy: listen on the socket: %w", err)
	}

	// The agent's uid may differ from the sidecar's.
	if err := os.Chmod(p.Socket, 0o666); err != nil { //nolint:gosec // the socket must be connectable by another uid
		_ = ln.Close()

		return fmt.Errorf("proxy: set the socket mode: %w", err)
	}

	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
	if gate != nil {
		srv.ErrorLog = log.New(io.Discard, "", 0)
		srv.BaseContext = func(net.Listener) context.Context { return ctx }
	}

	served := make(chan error, 1)

	go func() { served <- srv.Serve(ln) }()

	out.write(Line{Type: "ready"})

	eof := make(chan error, 1)

	go func() {
		if gate != nil {
			eof <- gate.read(stdin)

			return
		}

		_, _ = io.Copy(io.Discard, stdin)

		eof <- nil
	}()

	var result error

	select {
	case result = <-eof:
	case <-ctx.Done():
	case err := <-served:
		result = fmt.Errorf("proxy: %w", err)
	}

	if gate != nil {
		revoke()
	}

	// Let in-flight responses finish so their usage lines are written before
	// Run returns; a stream that outlasts the grace is cut.
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()

	if srv.Shutdown(shutdown) != nil {
		_ = srv.Close()
	}

	return result
}

func runClone(ctx context.Context, out *writer, c *CloneRequest) error {
	base, err := git.Clone(ctx, git.CloneSpec{
		URL: c.URL, Token: c.Token, BaseBranch: c.BaseBranch, Commit: c.Commit, Branch: c.Branch,
		MirrorDir: c.MirrorDir, WorkspaceDir: c.WorkspaceDir,
		Name: c.Name, Email: c.Email,
	})
	if err != nil {
		return err
	}

	out.write(Line{Type: "cloned", Commit: base})

	return nil
}

func runPush(ctx context.Context, out *writer, req *Request) error {
	p := req.Push

	res, err := git.Push(ctx, git.PushSpec{
		URL: p.URL, Token: p.Token, MirrorDir: p.MirrorDir,
		Ref: p.Ref, Commit: p.Commit, Branch: p.Branch, Expect: p.Expect,
	})
	if err != nil {
		return err
	}

	if res.Rejected != "" {
		out.write(Line{Type: "rejected", Branch: res.Branch, Error: scrub(res.Rejected, req)})

		return nil
	}

	out.write(Line{Type: "pushed", Branch: res.Branch})

	return nil
}

var urlRE = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S*`)

// scrub removes every secret and URL the request carried, and any other URL,
// from msg.
func scrub(msg string, req *Request) string {
	var secrets []string

	if req != nil {
		if c := req.Clone; c != nil {
			secrets = append(secrets, c.Token, c.URL)
		}

		if p := req.Push; p != nil {
			secrets = append(secrets, p.Token, p.URL)
		}

		if p := req.Proxy; p != nil && p.Inference != nil {
			secrets = append(secrets, p.Inference.StandIn)
		}

		if p := req.Proxy; p != nil && p.Model != nil {
			secrets = append(secrets, p.Model.Credential, p.Model.StandIn, p.Model.BaseURL)
		}
	}

	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "<redacted>")
		}
	}

	return urlRE.ReplaceAllString(msg, "<url>")
}
