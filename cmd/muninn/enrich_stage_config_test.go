package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	plugincfg "github.com/scrypster/muninndb/internal/config"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/plugin"
	enrichpkg "github.com/scrypster/muninndb/internal/plugin/enrich"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/rest"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

type stageRecordingOllama struct {
	mu     sync.Mutex
	stages []string
}

func (o *stageRecordingOllama) calls() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.stages)
}

func newStageRecordingOllama(t *testing.T) (*stageRecordingOllama, string) {
	t.Helper()
	prompts := enrichpkg.DefaultPrompts()
	stageOf := map[string]string{
		prompts.EntitiesSystem:      "entities",
		prompts.RelationshipsSystem: "relationships",
		prompts.ClassifySystem:      "classification",
		prompts.SummarizeSystem:     "summary",
	}
	replies := map[string]string{
		"probe":          "OK",
		"entities":       `{"entities":[{"name":"Ferngrove","type":"project","confidence":0.9},{"name":"PostgreSQL","type":"database","confidence":0.9}]}`,
		"relationships":  `{"relationships":[{"from":"Ferngrove","to":"PostgreSQL","type":"uses","weight":0.8}]}`,
		"classification": `{"memory_type":"decision","type_label":"storage_decision","category":"infrastructure","subcategory":"databases","tags":[]}`,
		"summary":        `{"summary":"Ferngrove moves its event store to PostgreSQL.","key_points":["event store on PostgreSQL"]}`,
	}
	o := &stageRecordingOllama{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if r.URL.Path != "/api/chat" || json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) == 0 {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		stage, ok := stageOf[req.Messages[0].Content]
		if !ok {
			stage = "probe"
		}
		o.mu.Lock()
		o.stages = append(o.stages, stage)
		o.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]string{"role": "assistant", "content": replies[stage]},
		})
	}))
	t.Cleanup(srv.Close)
	return o, "ollama://" + srv.Listener.Addr().String() + "/test-model"
}

func TestBuildEnricher_StageConfigReachesPipeline(t *testing.T) {
	off := false
	for _, tc := range []struct {
		name   string
		cfg    plugincfg.PluginConfig
		envURL bool
		want   []string
	}{
		{"defaults", plugincfg.PluginConfig{}, false, []string{"entities", "relationships", "classification", "summary"}},
		{"light", plugincfg.PluginConfig{EnrichMode: "light"}, false, []string{"summary"}},
		{"env override", plugincfg.PluginConfig{EnrichEntities: &off}, true, []string{"classification", "summary"}},
		{"entities only", plugincfg.PluginConfig{EnrichClassification: &off, EnrichRelationships: &off, EnrichSummary: &off}, false, []string{"entities"}},
		{"summary disabled in light", plugincfg.PluginConfig{EnrichMode: "light", EnrichSummary: &off}, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ollama, url := newStageRecordingOllama(t)
			t.Setenv("MUNINN_ENRICH_URL", "")
			if tc.envURL {
				t.Setenv("MUNINN_ENRICH_URL", url)
			} else {
				tc.cfg.EnrichURL = url
			}
			p, failure := buildEnricher(t.Context(), tc.cfg)
			if failure != nil {
				t.Fatal(failure.err)
			}
			defer p.Close()
			_, err := p.Enrich(t.Context(), &storage.Engram{Content: "Ferngrove uses PostgreSQL."}, plugin.AllEnrichmentStages)
			if len(tc.want) == 0 {
				if !errors.Is(err, plugin.ErrNothingToEnrich) {
					t.Errorf("disabled stages returned %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			want := append([]string{"probe"}, tc.want...)
			got := ollama.calls()
			t.Logf("Ollama calls = %v", got)
			if !slices.Equal(got, want) {
				t.Fatalf("Ollama calls = %v, want %v", got, want)
			}
		})
	}
}

func TestEnrichStageConfigLiveUpdate(t *testing.T) {
	ollama, url := newStageRecordingOllama(t)
	t.Setenv("MUNINN_ENRICH_URL", "")
	dir := t.TempDir()
	cfg := plugincfg.PluginConfig{EnrichURL: url, EnrichProvider: "ollama"}
	if err := plugincfg.SavePluginConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	p, failure := buildEnricher(t.Context(), cfg)
	if failure != nil {
		t.Fatal(failure.err)
	}
	defer p.Close()
	reg := plugin.NewRegistry()
	if err := reg.Register(p); err != nil {
		t.Fatal(err)
	}
	srv := rest.NewServer("localhost:0", nil, nil, nil, nil, rest.EmbedInfo{}, rest.EnrichInfo{}, reg, dir, nil)
	put := func(body string, status int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/admin/plugin-config", strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("PUT %s = %d, want %d: %s", body, rec.Code, status, rec.Body)
		}
	}
	put(`{"enrich_mode":"light","enrich_entities":false}`, http.StatusOK)
	put(`{"embed_provider":"local"}`, http.StatusOK)
	saved, err := plugincfg.LoadPluginConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if saved.EnrichURL != url || saved.EnrichMode != "light" || saved.EnrichEntities == nil || *saved.EnrichEntities {
		t.Errorf("lost enrichment settings on save: %+v", saved)
	}
	eng := &storage.Engram{Content: "Ferngrove uses PostgreSQL."}
	if _, err := p.Enrich(t.Context(), eng, plugin.AllEnrichmentStages); err != nil {
		t.Fatal(err)
	}
	if got := ollama.calls(); !slices.Equal(got, []string{"probe", "summary"}) {
		t.Errorf("Ollama after light update = %v", got)
	}
	put(`{"enrich_mode":"full","enrich_summary":false}`, http.StatusOK)
	put(`{"enrich_mode":"typo"}`, http.StatusBadRequest)
	if _, err := p.Enrich(t.Context(), eng, plugin.AllEnrichmentStages); err != nil {
		t.Fatal(err)
	}
	t.Logf("Ollama calls across updates = %v", ollama.calls())
	if got := ollama.calls(); !slices.Equal(got, []string{"probe", "summary", "classification"}) {
		t.Fatalf("Ollama after full update = %v", got)
	}
}

func TestBuildEnricher_InvalidStageConfigDoesNotContactProvider(t *testing.T) {
	ollama, url := newStageRecordingOllama(t)
	t.Setenv("MUNINN_ENRICH_URL", url)
	p, failure := buildEnricher(t.Context(), plugincfg.PluginConfig{EnrichMode: "typo"})
	if p != nil || failure == nil || !strings.Contains(failure.err.Error(), "enrich_mode") || len(ollama.calls()) != 0 {
		t.Fatalf("invalid mode: provider=%v, failure=%v, calls=%v", p, failure, ollama.calls())
	}
}

func TestReplayEnrichmentRunsOnlyMissingStages(t *testing.T) {
	ctx := t.Context()
	ollama, url := newStageRecordingOllama(t)
	t.Setenv("MUNINN_ENRICH_URL", url)
	p, failure := buildEnricher(ctx, plugincfg.PluginConfig{})
	if failure != nil {
		t.Fatal(failure.err)
	}
	defer p.Close()
	store := v2bridge.New(v2test.New(t), policy.NewSystemClock())
	defer store.Close()
	eng := engine.NewEngine(engine.EngineConfig{Store: store})
	defer eng.Stop()
	eng.SetEnrichPlugin(p)
	ws := store.ResolveVaultPrefix("default")
	id, err := store.WriteEngram(ctx, ws, &storage.Engram{State: storage.StateActive, Content: "Ferngrove uses PostgreSQL."})
	if err != nil {
		t.Fatal(err)
	}

	var completed uint16
	for _, step := range []struct {
		stages []string
		calls  []string
		added  uint16
	}{
		{[]string{"summary"}, []string{"summary"}, plugin.DigestSummarized},
		{[]string{"entities"}, []string{"entities"}, plugin.DigestEntities},
		{[]string{"relationships"}, []string{"relationships"}, plugin.DigestRelationships},
		{nil, []string{"classification"}, plugin.DigestClassified},
		{nil, nil, 0},
	} {
		before := len(ollama.calls())
		result, err := eng.ReplayEnrichment(ctx, "default", step.stages, 1, false)
		if err != nil {
			t.Fatal(err)
		}
		flags, err := store.GetDigestFlags(ctx, ws, id)
		if err != nil {
			t.Fatal(err)
		}
		completed |= step.added
		calls := ollama.calls()[before:]
		if !slices.Equal(calls, step.calls) || flags != completed {
			t.Errorf("replay %v: calls %v, flags %#x, want calls %v, flags %#x", step.stages, calls, flags, step.calls, completed)
		}
		if result.Failed != 0 || result.Processed+result.Skipped != 1 || (result.Skipped == 1) != (step.added == 0) {
			t.Errorf("replay %v: %+v", step.stages, result)
		}
	}
	entity, err := store.GetEntityRecord(ctx, ws, "PostgreSQL")
	if err != nil || entity == nil || entity.MentionCount != 1 || entity.Source != "replay:enrich" {
		t.Errorf("entity after replay = %+v, err = %v", entity, err)
	}
	var edges []storage.RelationshipRecord
	if err := store.ScanEngramRelationships(ctx, ws, id, func(r storage.RelationshipRecord) error {
		edges = append(edges, r)
		return nil
	}); err != nil || len(edges) != 1 || edges[0].Source != "replay:enrich" {
		t.Errorf("relationships after replay = %+v, err = %v", edges, err)
	}
}
