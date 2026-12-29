package main

import (
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/config"
	embedpkg "github.com/scrypster/muninndb/internal/plugin/embed"
	"github.com/stretchr/testify/require"
)

func TestServerSpaceConfig(t *testing.T) {
	t.Setenv("MUNINN_SPACE_ROLLBACK_GRACE", "")
	t.Setenv("MUNINN_SEMANTIC_CALIBRATION", "")
	t.Setenv("MUNINN_OLLAMA_URL", "ollama://localhost:11434/qwen3-embedding:4b")
	cfg := config.PluginConfig{EmbedProvider: "ollama", EmbedURL: "ollama://localhost:11434/nomic-embed-text"}
	client, err := embedpkg.NewEmbedService("ollama://localhost:11434/qwen3-embedding:4b")
	require.NoError(t, err)
	defer client.Close()
	info := resolveEmbedInfo(cfg)
	sc, err := serverSpaceConfig(nil, cfg, info, client)
	require.NoError(t, err)
	require.Equal(t, "ollama", sc.Spec.Provider)
	require.Equal(t, "qwen3-embedding:4b", sc.Spec.Model)
	require.Len(t, sc.Spec.EndpointID, 64)
	require.False(t, sc.CalibrationDisabled)
	require.False(t, sc.Bundled)
	t.Setenv("MUNINN_SEMANTIC_CALIBRATION", "off")
	t.Setenv("MUNINN_SPACE_ROLLBACK_GRACE", "72h")
	sc, err = serverSpaceConfig(nil, cfg, info, client)
	require.NoError(t, err)
	require.True(t, sc.CalibrationDisabled)
	require.Equal(t, 72*time.Hour, sc.Grace)
	t.Setenv("MUNINN_SPACE_ROLLBACK_GRACE", "-1s")
	_, err = serverSpaceConfig(nil, cfg, info, client)
	require.ErrorContains(t, err, "MUNINN_SPACE_ROLLBACK_GRACE")
	t.Setenv("MUNINN_SEMANTIC_CALIBRATION", "invalid")
	_, err = serverSpaceConfig(nil, cfg, info, client)
	require.ErrorContains(t, err, "MUNINN_SEMANTIC_CALIBRATION")
}
