package rest

import (
	"slices"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func newRESTEngine(t *testing.T) *engine.Engine {
	t.Helper()
	db := v2test.New(t)
	store := v2bridge.New(v2test.Publisher{Store: db}, policy.NewSystemClock())
	idx := fts.NewV2Index(store)
	embedder := activation.NewNoopEmbedder()
	eng := engine.NewEngine(engine.EngineConfig{
		Store:            store,
		FTSIndex:         idx,
		ActivationEngine: activation.New(store, activation.NewFTSAdapter(idx), nil, embedder),
		TriggerSystem:    trigger.New(store, trigger.NewFTSAdapter(idx), nil, embedder),
		Embedder:         embedder,
	})
	t.Cleanup(func() {
		eng.Stop()
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return eng
}

func TestRESTEngineWrapperListEngrams(t *testing.T) {
	eng := newRESTEngine(t)
	wrapper := NewEngineWrapper(eng, nil)
	store := eng.Store()
	ws := store.ResolveVaultPrefix("readings")
	tags := []string{"north", "rain"}
	for i, row := range []storage.Engram{
		{Concept: "January", Tags: tags, Confidence: 0.8},
		{Concept: "February", Tags: tags, Confidence: 0.7},
		{Concept: "March", Tags: []string{"north"}, Confidence: 0.8},
		{Concept: "April", Tags: tags, Confidence: 0.5},
		{Concept: "May", Tags: tags, Confidence: 0.8, State: storage.StatePaused},
		{Concept: "June", Tags: tags, Confidence: 0.9},
		{Concept: "July", Tags: tags, Confidence: 1},
		{Concept: "August", Tags: tags, Confidence: 0.8},
		{Concept: "September", State: storage.StateArchived},
		{Concept: "October", State: storage.StateSoftDeleted},
	} {
		row.CreatedAt = time.Date(2024, time.January+time.Month(i), 1, 0, 0, 0, 0, time.UTC)
		row.Content = row.Concept + " rainfall"
		if _, err := store.WriteEngram(t.Context(), ws, &row); err != nil {
			t.Fatal(err)
		}
	}

	for _, test := range []struct {
		name     string
		req      ListEngramsRequest
		total    int
		concepts []string
	}{
		{
			name:     "newest first",
			req:      ListEngramsRequest{Vault: "readings", Limit: 2, Offset: 1},
			total:    8,
			concepts: []string{"July", "June"},
		},
		{
			name: "filter before paging",
			req: ListEngramsRequest{
				Vault: "readings", Limit: 1, Offset: 1, Tags: tags, State: "active",
				Since: "2024-02-01T00:00:00Z", Before: "2024-08-01T00:00:00Z",
				MinConf: 0.7, MaxConf: 0.9,
			},
			total:    2,
			concepts: []string{"February"},
		},
		{
			name:     "past the last page",
			req:      ListEngramsRequest{Vault: "readings", Limit: 2, Offset: 1000},
			total:    8,
			concepts: []string{},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := wrapper.ListEngrams(t.Context(), &test.req)
			if err != nil {
				t.Fatal(err)
			}
			if got.Total != test.total || got.Limit != test.req.Limit || got.Offset != test.req.Offset {
				t.Errorf("total/limit/offset = %d/%d/%d, want %d/%d/%d", got.Total, got.Limit, got.Offset, test.total, test.req.Limit, test.req.Offset)
			}
			if got.Engrams == nil {
				t.Fatal("expected an array of engrams, got nil")
			}
			var concepts []string
			for _, item := range got.Engrams {
				concepts = append(concepts, item.Concept)
			}
			if !slices.Equal(concepts, test.concepts) {
				t.Errorf("concepts = %v, want %v", concepts, test.concepts)
			}
		})
	}
}

func TestRESTEngineWrapperStatWithoutHNSW(t *testing.T) {
	wrapper := NewEngineWrapper(newRESTEngine(t), nil)
	ctx := t.Context()
	if _, err := wrapper.Write(ctx, &WriteRequest{Vault: "readings", Concept: "rain", Content: "3 mm"}); err != nil {
		t.Fatal(err)
	}
	got, err := wrapper.Stat(ctx, &StatRequest{Vault: "readings"})
	if err != nil {
		t.Fatal(err)
	}
	if got.EngramCount != 1 || got.IndexSize != 0 {
		t.Errorf("want one engram and zero index bytes, got %+v", got)
	}
}
