package codex

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReportedVersion(t *testing.T) {
	for _, version := range []string{Version, "0.1.2"} {
		got, err := parseVersion([]byte("codex-cli " + version + "\n"))
		require.NoError(t, err)
		assert.Equal(t, version, got)
	}

	for _, out := range []string{"", "codex-cli", "codex-cli 1.2", "other 1.2.3", "codex-cli 1.2.3\ncodex-cli 2.0.0"} {
		_, err := parseVersion([]byte(out))
		assert.Error(t, err)
	}
}
