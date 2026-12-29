package rest

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
)

type restTestEnrichPlugin struct {
	result *plugin.EnrichmentResult
	calls  atomic.Int32
}

func (p *restTestEnrichPlugin) Name() string            { return "rest-test-enrich" }
func (p *restTestEnrichPlugin) Tier() plugin.PluginTier { return plugin.TierEnrich }
func (p *restTestEnrichPlugin) Init(_ context.Context, _ plugin.PluginConfig) error {
	return nil
}
func (p *restTestEnrichPlugin) Close() error { return nil }
func (p *restTestEnrichPlugin) Enrich(_ context.Context, _ *plugin.Engram, _ plugin.EnrichmentStages) (*plugin.EnrichmentResult, error) {
	p.calls.Add(1)
	return p.result, nil
}

func TestRESTEngineWrapperRetryEnrich_PersistsDigestAndGraphData(t *testing.T) {
	eng := newRESTEngine(t)

	ctx := context.Background()
	vault := "rest-retry-enrich"
	writeResp, err := eng.Write(ctx, &WriteRequest{
		Vault:   vault,
		Concept: "retry enrich regression",
		Content: "service relies on postgres and redis",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	wrapper := &RESTEngineWrapper{engine: eng, enricher: &restTestEnrichPlugin{
		result: &plugin.EnrichmentResult{
			Summary:    "service depends on postgres and redis",
			KeyPoints:  []string{"postgres stores state", "redis handles caching"},
			MemoryType: "task",
			TypeLabel:  "dependency_note",
			Entities: []plugin.ExtractedEntity{
				{Name: "postgres", Type: "database", Confidence: 0.9},
				{Name: "redis", Type: "database", Confidence: 0.8},
			},
			Relationships: []plugin.ExtractedRelation{
				{FromEntity: "postgres", ToEntity: "redis", RelType: "cooperates_with", Weight: 0.7},
			},
		},
	}}

	ulid, err := storage.ParseULID(writeResp.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}

	if _, err := wrapper.RetryEnrich(ctx, vault, writeResp.ID); err != nil {
		t.Fatalf("RetryEnrich: %v", err)
	}

	ws := eng.Store().ResolveVaultPrefix(vault)
	got, err := eng.Store().GetEngram(ctx, ws, ulid)
	if err != nil {
		t.Fatalf("GetEngram: %v", err)
	}
	if got.Summary != "service depends on postgres and redis" {
		t.Fatalf("Summary = %q", got.Summary)
	}
	if got.MemoryType != storage.TypeTask {
		t.Fatalf("MemoryType = %v, want %v", got.MemoryType, storage.TypeTask)
	}
	if got.TypeLabel != "dependency_note" {
		t.Fatalf("TypeLabel = %q", got.TypeLabel)
	}

	flags, err := eng.Store().GetDigestFlags(ctx, ws, ulid)
	if err != nil {
		t.Fatalf("GetDigestFlags: %v", err)
	}
	if flags&plugin.DigestSummarized == 0 {
		t.Fatalf("expected DigestSummarized flag, flags=%08b", flags)
	}
	if flags&plugin.DigestClassified == 0 {
		t.Fatalf("expected DigestClassified flag, flags=%08b", flags)
	}
	if flags&plugin.DigestEntities == 0 {
		t.Fatalf("expected DigestEntities flag, flags=%08b", flags)
	}
	if flags&plugin.DigestRelationships == 0 {
		t.Fatalf("expected DigestRelationships flag, flags=%08b", flags)
	}

	postgres, err := eng.Store().GetEntityRecord(ctx, ws, "postgres")
	if err != nil {
		t.Fatalf("GetEntityRecord(postgres): %v", err)
	}
	if postgres == nil {
		t.Fatal("expected postgres entity record")
	}

	var linkedEngramIDs []storage.ULID
	if err := eng.Store().ScanEntityEngrams(ctx, "postgres", func(gotWS [8]byte, id storage.ULID) error {
		if gotWS == ws {
			linkedEngramIDs = append(linkedEngramIDs, id)
		}
		return nil
	}); err != nil {
		t.Fatalf("ScanEntityEngrams: %v", err)
	}
	if len(linkedEngramIDs) == 0 || linkedEngramIDs[0] != ulid {
		t.Fatalf("expected postgres entity link for engram %s, got %v", writeResp.ID, linkedEngramIDs)
	}

	var relationships []storage.RelationshipRecord
	if err := eng.Store().ScanRelationships(ctx, ws, func(record storage.RelationshipRecord) error {
		relationships = append(relationships, record)
		return nil
	}); err != nil {
		t.Fatalf("ScanRelationships: %v", err)
	}
	if len(relationships) == 0 {
		t.Fatal("expected retry-enrich to persist relationship records")
	}
	coOccurrenceSeen := false
	for _, rel := range relationships {
		if rel.FromEntity == "postgres" && rel.ToEntity == "redis" && rel.RelType == "cooperates_with" {
			coOccurrenceSeen = true
			break
		}
	}
	if !coOccurrenceSeen {
		t.Fatalf("expected persisted relationship for postgres->redis, got %+v", relationships)
	}

	clusterCount := 0
	if err := eng.Store().ScanEntityClusters(ctx, ws, 1, func(nameA, nameB string, count int) error {
		if (nameA == "postgres" && nameB == "redis") || (nameA == "redis" && nameB == "postgres") {
			clusterCount = count
		}
		return nil
	}); err != nil {
		t.Fatalf("ScanEntityClusters: %v", err)
	}
	if clusterCount == 0 {
		t.Fatal("expected retry-enrich to persist co-occurrence data")
	}

	links, err := wrapper.GetEngramLinks(ctx, &GetEngramLinksRequest{ID: writeResp.ID, Vault: vault})
	if err != nil {
		t.Fatalf("GetEngramLinks: %v", err)
	}
	if len(links.Links) != 0 {
		t.Fatalf("expected entity/relationship persistence without engram-association side effects, got %+v", links.Links)
	}
}

func TestRESTEngineWrapperRetryEnrich_NilResultReturnsError(t *testing.T) {
	eng := newRESTEngine(t)

	ctx := context.Background()
	vault := "rest-retry-enrich-nil"
	writeResp, err := eng.Write(ctx, &WriteRequest{
		Vault:   vault,
		Concept: "retry enrich nil result",
		Content: "plugin returned nil",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	wrapper := &RESTEngineWrapper{engine: eng, enricher: &restTestEnrichPlugin{}}
	if _, err := wrapper.RetryEnrich(ctx, vault, writeResp.ID); err == nil {
		t.Fatal("expected RetryEnrich to reject nil enrichment result")
	}
}

func TestRESTEngineWrapperRetryEnrich_VaultWriteAdmissionBlocksClearResurrection(t *testing.T) {
	eng := newRESTEngine(t)
	ctx := context.Background()
	const vault = "rest-retry-clear"
	writeResp, err := eng.Write(ctx, &WriteRequest{
		Vault:   vault,
		Concept: "rest-retry-clear-guard",
		Content: "entity-only REST retry must hold vault write admission",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	ws := eng.Store().ResolveVaultPrefix(vault)
	id, err := storage.ParseULID(writeResp.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}

	paused := make(chan struct{})
	resume := make(chan struct{})
	restore := storage.SetRMWHookForTesting(func(op string, _ [8]byte, hookID storage.ULID) {
		if op == "ApplyManualEnrichment:afterRead" && hookID == id {
			close(paused)
			<-resume
		}
	})

	wrapper := &RESTEngineWrapper{
		engine: eng,
		enricher: &restTestEnrichPlugin{
			result: &plugin.EnrichmentResult{
				Entities: []plugin.ExtractedEntity{{Name: "RESTRetryGuard", Type: "service", Confidence: 0.9}},
			},
		},
	}
	done := make(chan error, 1)
	go func() {
		_, rErr := wrapper.RetryEnrich(ctx, vault, writeResp.ID)
		done <- rErr
	}()

	select {
	case <-paused:
	case <-time.After(2 * time.Second):
		restore()
		close(resume)
		t.Fatal("REST RetryEnrich did not reach ApplyManualEnrichment:afterRead")
	}

	if err := eng.ClearVault(ctx, vault); !errors.Is(err, auth.ErrVaultBusy) {
		close(resume)
		restore()
		t.Fatalf("ClearVault during REST RetryEnrich = %v, want auth.ErrVaultBusy", err)
	}

	close(resume)
	if err := <-done; err != nil {
		restore()
		t.Fatalf("REST RetryEnrich after resume: %v", err)
	}
	restore()

	if err := eng.ClearVault(ctx, vault); err != nil {
		t.Fatalf("ClearVault after REST RetryEnrich: %v", err)
	}
	if _, err := wrapper.RetryEnrich(ctx, vault, writeResp.ID); err == nil {
		t.Fatal("REST RetryEnrich succeeded on cleared engram")
	}
	if got, err := eng.Store().GetEngramUncached(ctx, ws, id); err == nil && got != nil {
		t.Fatalf("REST RetryEnrich resurrected cleared engram: %+v", got)
	}
}

func TestRESTEngineWrapperRetryEnrich_ExpiredActiveRowMakesZeroProviderCalls(t *testing.T) {
	eng := newRESTEngine(t)
	ctx := context.Background()
	vault := "rest-retry-expired"
	ws := eng.Store().ResolveVaultPrefix(vault)
	id, err := eng.Store().WriteEngram(ctx, ws, &storage.Engram{
		State:      storage.StateActive,
		Concept:    "expired rest row",
		Content:    "expired private text",
		ValidUntil: time.Now().Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("WriteEngram: %v", err)
	}
	enricher := &restTestEnrichPlugin{result: &plugin.EnrichmentResult{Summary: "should never run"}}
	wrapper := &RESTEngineWrapper{engine: eng, enricher: enricher}
	if resp, err := wrapper.RetryEnrich(ctx, vault, id.String()); !errors.Is(err, plugin.ErrEnrichmentSupersededDeleted) || resp != nil {
		t.Fatalf("REST RetryEnrich on expired row = (%+v, %v), want ErrEnrichmentSupersededDeleted", resp, err)
	}
	if enricher.calls.Load() != 0 {
		t.Fatalf("REST RetryEnrich made %d provider calls for expired row, want 0", enricher.calls.Load())
	}
}
