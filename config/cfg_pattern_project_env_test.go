package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPatternProjectRevisionLimitDefaultAndEnv(t *testing.T) {
	t.Setenv("AUTH_JWT_SECRET", "test-secret")
	t.Setenv("PATTERN_PROJECT_REVISION_LIMIT", "")

	cfg, err := LoadConfig("")
	require.NoError(t, err)
	require.Equal(t, 50, cfg.PatternProjects.RevisionLimit)

	t.Setenv("PATTERN_PROJECT_REVISION_LIMIT", "17")
	cfg, err = LoadConfig("")
	require.NoError(t, err)
	require.Equal(t, 17, cfg.PatternProjects.RevisionLimit)
}
