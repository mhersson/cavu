package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/proc"
)

func TestScreenHelperOnlyInImage(t *testing.T) {
	if marker, err := os.Stat(proc.SandboxMarker); err == nil && marker.Mode().IsRegular() {
		assert.True(t, commands[codex.ScreenHelper].internal)
	} else {
		assert.NotContains(t, commands, codex.ScreenHelper)
	}
}
