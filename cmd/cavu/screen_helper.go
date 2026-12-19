package main

import (
	"context"
	"io"
	"os"

	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/proc"
)

func init() {
	if marker, err := os.Stat(proc.SandboxMarker); err == nil && marker.Mode().IsRegular() {
		commands[codex.ScreenHelper] = command{
			internal: true,
			summary:  "screen one issue without tools",
			run: func(ctx context.Context, args []string, stdin io.Reader, stdout, _ io.Writer) error {
				if len(args) != 0 {
					return exitError{code: 2}
				}

				if codex.ServeScreen(ctx, stdin, stdout) != nil {
					return exitError{code: 1}
				}

				return nil
			},
		}
	}
}
