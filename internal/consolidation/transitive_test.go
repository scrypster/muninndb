package consolidation

import (
	"context"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

func TestTransitiveInference_BasicTriangle(t *testing.T) {
	store, cleanup := testStore(t)
	defer cleanup()

	ctx := context.Background()
	wsPrefix := store.ResolveVaultPrefix("transitive_test")

	// Create 3 engrams: A, B, C
	a := &storage.Engram{Concept: "a", Content: "content a", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	b := &storage.Engram{Concept: "b", Content: "content b", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	c := &storage.Engram{Concept: "c", Content: "content c", Confidence: 1.0, Relevance: 0.8, Stability: 30}

	idA, _ := store.WriteEngram(ctx, wsPrefix, a)
	idB, _ := store.WriteEngram(ctx, wsPrefix, b)
	idC, _ := store.WriteEngram(ctx, wsPrefix, c)

	// A→B with weight 0.8, B→C with weight 0.9 (both above 0.7 threshold)
	store.WriteAssociation(ctx, wsPrefix, idA, idB, &storage.Association{
		TargetID: idB, Weight: 0.8, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})
	store.WriteAssociation(ctx, wsPrefix, idB, idC, &storage.Association{
		TargetID: idC, Weight: 0.9, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})

	w := &Worker{MaxTransitive: 100}
	report := &ConsolidationReport{}
	if err := w.runPhase5TransitiveInference(ctx, store, wsPrefix, report); err != nil {
		t.Fatal(err)
	}

	if report.InferredEdges != 1 {
		t.Errorf("expected 1 inferred edge (A→C), got %d", report.InferredEdges)
	}

	// Verify A→C was created with weight = 0.8 * 0.9 * 0.8 = 0.576
	weight, err := store.GetAssocWeight(ctx, wsPrefix, idA, idC)
	if err != nil {
		t.Fatal(err)
	}
	expected := float32(0.8 * 0.9 * 0.8)
	if weight < expected-0.01 || weight > expected+0.01 {
		t.Errorf("inferred weight = %v, want ~%v", weight, expected)
	}
}

func TestTransitiveInference_SkipsBelowThreshold(t *testing.T) {
	store, cleanup := testStore(t)
	defer cleanup()

	ctx := context.Background()
	wsPrefix := store.ResolveVaultPrefix("transitive_low")

	a := &storage.Engram{Concept: "a", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	b := &storage.Engram{Concept: "b", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	c := &storage.Engram{Concept: "c", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}

	idA, _ := store.WriteEngram(ctx, wsPrefix, a)
	idB, _ := store.WriteEngram(ctx, wsPrefix, b)
	idC, _ := store.WriteEngram(ctx, wsPrefix, c)

	// A→B with weight 0.5 (below 0.7 threshold)
	store.WriteAssociation(ctx, wsPrefix, idA, idB, &storage.Association{
		TargetID: idB, Weight: 0.5, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})
	store.WriteAssociation(ctx, wsPrefix, idB, idC, &storage.Association{
		TargetID: idC, Weight: 0.9, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})

	w := &Worker{MaxTransitive: 100}
	report := &ConsolidationReport{}
	if err := w.runPhase5TransitiveInference(ctx, store, wsPrefix, report); err != nil {
		t.Fatal(err)
	}

	if report.InferredEdges != 0 {
		t.Errorf("expected 0 inferred edges (A→B below threshold), got %d", report.InferredEdges)
	}
}

func TestTransitiveInference_SkipsExisting(t *testing.T) {
	store, cleanup := testStore(t)
	defer cleanup()

	ctx := context.Background()
	wsPrefix := store.ResolveVaultPrefix("transitive_exists")

	a := &storage.Engram{Concept: "a", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	b := &storage.Engram{Concept: "b", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	c := &storage.Engram{Concept: "c", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}

	idA, _ := store.WriteEngram(ctx, wsPrefix, a)
	idB, _ := store.WriteEngram(ctx, wsPrefix, b)
	idC, _ := store.WriteEngram(ctx, wsPrefix, c)

	// A→B, B→C both above threshold
	store.WriteAssociation(ctx, wsPrefix, idA, idB, &storage.Association{
		TargetID: idB, Weight: 0.8, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})
	store.WriteAssociation(ctx, wsPrefix, idB, idC, &storage.Association{
		TargetID: idC, Weight: 0.9, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})
	// A→C already exists
	store.WriteAssociation(ctx, wsPrefix, idA, idC, &storage.Association{
		TargetID: idC, Weight: 0.3, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})

	w := &Worker{MaxTransitive: 100}
	report := &ConsolidationReport{}
	if err := w.runPhase5TransitiveInference(ctx, store, wsPrefix, report); err != nil {
		t.Fatal(err)
	}

	if report.InferredEdges != 0 {
		t.Errorf("expected 0 inferred edges (A→C already exists), got %d", report.InferredEdges)
	}
}

func TestTransitiveInference_RespectsMaxLimit(t *testing.T) {
	store, cleanup := testStore(t)
	defer cleanup()

	ctx := context.Background()
	wsPrefix := store.ResolveVaultPrefix("transitive_limit")

	// Create a hub B connected to many C nodes via A→B→C1, A→B→C2, etc.
	a := &storage.Engram{Concept: "a", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	b := &storage.Engram{Concept: "b", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	idA, _ := store.WriteEngram(ctx, wsPrefix, a)
	idB, _ := store.WriteEngram(ctx, wsPrefix, b)

	store.WriteAssociation(ctx, wsPrefix, idA, idB, &storage.Association{
		TargetID: idB, Weight: 0.8, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})

	for i := 0; i < 10; i++ {
		c := &storage.Engram{Concept: "c", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}
		idC, _ := store.WriteEngram(ctx, wsPrefix, c)
		store.WriteAssociation(ctx, wsPrefix, idB, idC, &storage.Association{
			TargetID: idC, Weight: 0.8, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
		})
	}

	w := &Worker{MaxTransitive: 3}
	report := &ConsolidationReport{}
	if err := w.runPhase5TransitiveInference(ctx, store, wsPrefix, report); err != nil {
		t.Fatal(err)
	}

	if report.InferredEdges > 3 {
		t.Errorf("expected max 3 inferred edges, got %d", report.InferredEdges)
	}
}

func TestTransitiveInference_EmptyVault(t *testing.T) {
	store, cleanup := testStore(t)
	defer cleanup()

	ctx := context.Background()
	wsPrefix := store.ResolveVaultPrefix("transitive_empty")

	w := &Worker{MaxTransitive: 100}
	report := &ConsolidationReport{}
	if err := w.runPhase5TransitiveInference(ctx, store, wsPrefix, report); err != nil {
		t.Fatal(err)
	}

	if report.InferredEdges != 0 {
		t.Errorf("empty vault should produce 0 inferred edges, got %d", report.InferredEdges)
	}
}

func TestTransitiveInference_NoOutgoingFromB(t *testing.T) {
	store, cleanup := testStore(t)
	defer cleanup()

	ctx := context.Background()
	wsPrefix := store.ResolveVaultPrefix("transitive_no_b")

	a := &storage.Engram{Concept: "a", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	b := &storage.Engram{Concept: "b", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}

	idA, _ := store.WriteEngram(ctx, wsPrefix, a)
	idB, _ := store.WriteEngram(ctx, wsPrefix, b)

	// A→B high weight, but B has no outgoing edges
	store.WriteAssociation(ctx, wsPrefix, idA, idB, &storage.Association{
		TargetID: idB, Weight: 0.9, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})

	w := &Worker{MaxTransitive: 100}
	report := &ConsolidationReport{}
	if err := w.runPhase5TransitiveInference(ctx, store, wsPrefix, report); err != nil {
		t.Fatal(err)
	}

	if report.InferredEdges != 0 {
		t.Errorf("no B→C edges: expected 0 inferred, got %d", report.InferredEdges)
	}
}

func TestTransitiveInference_DryRun(t *testing.T) {
	store, cleanup := testStore(t)
	defer cleanup()

	ctx := context.Background()
	wsPrefix := store.ResolveVaultPrefix("transitive_dry")

	a := &storage.Engram{Concept: "a", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	b := &storage.Engram{Concept: "b", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}
	c := &storage.Engram{Concept: "c", Content: "x", Confidence: 1.0, Relevance: 0.8, Stability: 30}

	idA, _ := store.WriteEngram(ctx, wsPrefix, a)
	idB, _ := store.WriteEngram(ctx, wsPrefix, b)
	idC, _ := store.WriteEngram(ctx, wsPrefix, c)

	store.WriteAssociation(ctx, wsPrefix, idA, idB, &storage.Association{
		TargetID: idB, Weight: 0.8, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})
	store.WriteAssociation(ctx, wsPrefix, idB, idC, &storage.Association{
		TargetID: idC, Weight: 0.9, Confidence: 1.0, RelType: storage.RelSupports, CreatedAt: time.Now(),
	})

	w := &Worker{DryRun: true, MaxTransitive: 100}
	report := &ConsolidationReport{}
	if err := w.runPhase5TransitiveInference(ctx, store, wsPrefix, report); err != nil {
		t.Fatal(err)
	}

	if report.InferredEdges != 1 {
		t.Errorf("expected 1 inferred edge in dry run, got %d", report.InferredEdges)
	}

	weight, _ := store.GetAssocWeight(ctx, wsPrefix, idA, idC)
	if weight > 0 {
		t.Errorf("dry run should not write association, but found weight %v", weight)
	}
}

func TestTransitiveInferenceCountsEachMissingPairOnce(t *testing.T) {
	ctx := t.Context()
	store, cleanup := testStore(t)
	defer cleanup()
	const vault = "diamond"
	ws := store.ResolveVaultPrefix(vault)
	var ids [5]storage.ULID
	for i := range ids {
		id, err := store.WriteEngram(ctx, ws, &storage.Engram{Concept: "node", Content: "note", Relevance: .4})
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	link := func(from, to int, weight float32) {
		t.Helper()
		edge := &storage.Association{TargetID: ids[to], RelType: storage.RelSupports, Weight: weight, Confidence: 1}
		if err := store.WriteAssociation(ctx, ws, ids[from], ids[to], edge); err != nil {
			t.Fatal(err)
		}
	}
	link(0, 1, .9)
	link(0, 2, .8)
	for _, bridge := range []int{1, 2} {
		link(bridge, 3, .8)
		link(bridge, 4, .8)
	}
	link(0, 3, 0)
	worker := NewWorker(&mockEngineInterface{store: store})
	for _, pass := range []struct {
		dry                bool
		newEdges, outgoing int
	}{{true, 1, 3}, {false, 1, 4}, {false, 0, 4}} {
		worker.DryRun = pass.dry
		report, err := worker.RunOnce(ctx, vault)
		if err != nil || len(report.Errors) > 0 {
			t.Fatalf("consolidate: %+v, %v", report, err)
		}
		if report.InferredEdges != pass.newEdges {
			t.Errorf("dry=%t: inferred %d, want %d", pass.dry, report.InferredEdges, pass.newEdges)
		}
		outgoing, err := store.GetAssociations(ctx, ws, ids[:1], 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(outgoing[ids[0]]) != pass.outgoing {
			t.Errorf("dry=%t: got %d outgoing, want %d", pass.dry, len(outgoing[ids[0]]), pass.outgoing)
		}
		for _, edge := range outgoing[ids[0]] {
			if edge.TargetID == ids[3] && (edge.Weight != 0 || edge.RelType != storage.RelSupports) {
				t.Errorf("existing link changed: %+v", edge)
			}
		}
	}
}
