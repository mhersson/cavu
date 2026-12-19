// Package codex adapts the pinned Codex executable and ChatGPT authorization to CAVU.
package codex

import (
	"bytes"
	"context"
	"fmt"
	"regexp"

	"github.com/mhersson/cavu/internal/proc"
)

// Version pins the release exercised by the app-server conformance tests.
const Version = "0.179.0"

// SHA512 holds npm dist.integrity decoded from base64 for each
// @openai/codex version with the -linux-x64 or -linux-arm64 suffix.
var SHA512 = map[string]string{
	"amd64": "e3edec707b872f22e4c2f7ae20489f4ef05e349abe3fae98d52fdefdbe83849d3b7a0a1bb34ca37cba83b7878b82b287a868e364e6463c2ec3e84c6519604ca8",
	"arm64": "942f2bbbbf41aac338e4c812e460fba1160ab9c469ecaacaad23e493d58c79c3993c9d8cf4741cfd10079fb92e8ef7af4b9503406d5df9e04013102f2fd8d3ce",
}

var versionPattern = regexp.MustCompile(`^codex-cli ([0-9]+\.[0-9]+\.[0-9]+)$`)

// Probe reads the installed release without starting a session.
func Probe(ctx context.Context, t proc.Target) (string, error) {
	var out bytes.Buffer

	if err := proc.Run(ctx, t, proc.Command{Argv: []string{"codex", "--version"}, Stdout: &out}, nil); err != nil {
		return "", fmt.Errorf("codex: probe: %w", err)
	}

	return parseVersion(out.Bytes())
}

func parseVersion(out []byte) (string, error) {
	match := versionPattern.FindSubmatch(bytes.TrimSpace(out))
	if match == nil {
		return "", fmt.Errorf("codex: unexpected version output %q", out)
	}

	return string(match[1]), nil
}
