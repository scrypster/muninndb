package main

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/provider"
	"github.com/scrypster/muninndb/internal/transport/rest"
	"github.com/scrypster/muninndb/internal/v2/spaces"
)

func serverSpaceConfig(db *pebble.DB, cfg config.PluginConfig, info rest.EmbedInfo, client plugin.EmbedPlugin) (*engine.SpaceConfig, error) {
	if client == nil {
		return nil, nil
	}
	spec := spaces.SpaceSpec{
		Provider:      strings.TrimPrefix(client.Name(), "embed-"),
		EndpointID:    "default",
		Model:         info.Model,
		Revision:      "concept-content-v1",
		Dim:           client.Dimension(),
		Pooling:       "provider",
		Truncation:    "provider",
		Normalization: "l2",
		Quantization:  "float32-int8",
	}
	if model, ok := client.(interface{ Model() string }); ok && model.Model() != "" {
		spec.Model = model.Model()
	}
	sc := &engine.SpaceConfig{DB: db, Clock: provider.SystemClock(), Dimension: client.Dimension, Passage: client}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MUNINN_SEMANTIC_CALIBRATION"))) {
	case "off":
		sc.CalibrationDisabled = true
	case "", "on":
	default:
		return nil, fmt.Errorf("MUNINN_SEMANTIC_CALIBRATION must be on or off")
	}
	if value := os.Getenv("MUNINN_SPACE_ROLLBACK_GRACE"); value != "" {
		grace, err := time.ParseDuration(value)
		if err != nil || grace <= 0 {
			return nil, fmt.Errorf("MUNINN_SPACE_ROLLBACK_GRACE must be a positive duration")
		}
		sc.Grace = grace
	}
	switch spec.Provider {
	case "local":
		spec.Pooling = "cls"
		spec.Truncation = "256"
		if cfg.EmbedProvider == "local" && cfg.EmbedModelPath != "" {
			spec.Model = info.Model
			spec.QueryPrefix = cfg.EmbedQueryPrefix
			spec.PassagePrefix = cfg.EmbedPassagePrefix
			spec.Pooling = cmp.Or(cfg.EmbedPooling, "cls")
			spec.Truncation = strconv.Itoa(cmp.Or(cfg.EmbedMaxTokens, 256))
			for _, path := range []string{cfg.EmbedModelPath, cfg.EmbedTokenizerPath} {
				file, err := os.Open(path)
				if err != nil {
					return nil, err
				}
				digest := sha256.New()
				_, err = io.Copy(digest, file)
				file.Close()
				if err != nil {
					return nil, err
				}
				spec.Revision += fmt.Sprintf("-%x", digest.Sum(nil))
			}
		} else {
			sc.Bundled = spec.Model == "bge-small-en-v1.5"
		}
	case "ollama", "openai":
		endpoint := os.Getenv("MUNINN_" + strings.ToUpper(spec.Provider) + "_URL")
		if endpoint == "" && cfg.EmbedProvider == spec.Provider && (spec.Provider != "openai" || os.Getenv("MUNINN_OPENAI_KEY") == "") {
			endpoint = cfg.EmbedURL
		}
		if spec.Provider == "openai" {
			resolved, err := resolveOpenAIEmbedProviderURL(endpoint)
			if err != nil {
				return nil, err
			}
			endpoint = resolved
		}
		parsed, err := plugin.ParseProviderURL(endpoint)
		if err != nil {
			return nil, err
		}
		spec.EndpointID = fmt.Sprintf("%x", sha256.Sum256([]byte(parsed.BaseURL)))
	}
	sc.Spec = spec
	if spec.Dim == 0 {
		spec.Dim = 1
	}
	_, err := spec.ID()
	return sc, err
}
