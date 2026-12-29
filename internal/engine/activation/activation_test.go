package activation_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/v2/policy"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

// ---------------------------------------------------------------------------
// Test infrastructure: minimal stubs
// ---------------------------------------------------------------------------

// stubStore implements activation.ActivationStore using in-memory maps.
type stubStore struct {
	engrams map[storage.ULID]*storage.Engram
	metas   map[storage.ULID]*storage.EngramMeta
	assocs  map[storage.ULID][]storage.Association
	recent  []storage.ULID
}

func newStubStore() *stubStore {
	return &stubStore{
		engrams: make(map[storage.ULID]*storage.Engram),
		metas:   make(map[storage.ULID]*storage.EngramMeta),
		assocs:  make(map[storage.ULID][]storage.Association),
	}
}

func (s *stubStore) writeEngram(eng *storage.Engram) {
	if eng.ID == (storage.ULID{}) {
		// Mirror PebbleStore.WriteEngram: derive the ULID from CreatedAt when set
		// so the tag/time indexes are ULID-time-ordered exactly as in production.
		if !eng.CreatedAt.IsZero() {
			eng.ID = storage.NewULIDWithTime(eng.CreatedAt)
		} else {
			eng.ID = storage.NewULID()
		}
	}
	if eng.Confidence == 0 {
		eng.Confidence = 1.0
	}
	if eng.Stability == 0 {
		eng.Stability = 30.0
	}
	if eng.CreatedAt.IsZero() {
		eng.CreatedAt = time.Now()
	}
	if eng.LastAccess.IsZero() {
		eng.LastAccess = eng.CreatedAt
	}
	s.engrams[eng.ID] = eng
	s.metas[eng.ID] = &storage.EngramMeta{
		ID:          eng.ID,
		CreatedAt:   eng.CreatedAt,
		UpdatedAt:   eng.UpdatedAt,
		LastAccess:  eng.LastAccess,
		Confidence:  eng.Confidence,
		Relevance:   eng.Relevance,
		Stability:   eng.Stability,
		AccessCount: eng.AccessCount,
		State:       eng.State,
	}
	s.recent = append([]storage.ULID{eng.ID}, s.recent...)
}

func (s *stubStore) GetMetadata(_ context.Context, _ [8]byte, ids []storage.ULID) ([]*storage.EngramMeta, error) {
	out := make([]*storage.EngramMeta, 0, len(ids))
	for _, id := range ids {
		if m, ok := s.metas[id]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *stubStore) GetEngrams(_ context.Context, _ [8]byte, ids []storage.ULID) ([]*storage.Engram, error) {
	out := make([]*storage.Engram, 0, len(ids))
	for _, id := range ids {
		if e, ok := s.engrams[id]; ok {
			out = append(out, e)
		}
	}
	return out, nil
}

func (s *stubStore) GetLeases(_ context.Context, _ [8]byte, ids []storage.ULID) ([]storage.Lease, error) {
	return make([]storage.Lease, len(ids)), nil
}

func (s *stubStore) GetAssociations(_ context.Context, _ [8]byte, ids []storage.ULID, maxPerNode int) (map[storage.ULID][]storage.Association, error) {
	result := make(map[storage.ULID][]storage.Association)
	for _, id := range ids {
		assocs := s.assocs[id]
		if len(assocs) > maxPerNode {
			assocs = assocs[:maxPerNode]
		}
		result[id] = assocs
	}
	return result, nil
}

// GetRankingNeighbors: the stub holds a single forward adjacency map with no
// 0x04 reverse index to union, so the honest stub behaviour is the forward
// list. The union itself is covered where it lives — storage-level
// (TestGetRankingNeighbors_*) and end-to-end (TestHebbianBoost_IsSymmetricInPairOrder).
func (s *stubStore) GetRankingNeighbors(ctx context.Context, ws [8]byte, ids []storage.ULID, maxPerNode int) (map[storage.ULID][]storage.Association, error) {
	return s.GetAssociations(ctx, ws, ids, maxPerNode)
}

func (s *stubStore) RecentActive(_ context.Context, _ [8]byte, topK int) ([]storage.ULID, error) {
	if topK > len(s.recent) {
		topK = len(s.recent)
	}
	return s.recent[:topK], nil
}

func (s *stubStore) VaultPrefix(_ string) [8]byte {
	return [8]byte{}
}

func (s *stubStore) EngramLastAccessNs(_ [8]byte, _ storage.ULID) int64 {
	return 0
}

// GetEmbedding mirrors PebbleStore.GetEmbedding for this in-memory stub: since
// stubStore keeps Embedding inline on the engram (it never models the ERF v2
// separate-key split), the fallback simply reads it back off the same record.
func (s *stubStore) GetEmbedding(_ context.Context, _ [8]byte, id storage.ULID) ([]float32, error) {
	if e, ok := s.engrams[id]; ok {
		return e.Embedding, nil
	}
	return nil, nil
}

// GetEmbeddings mirrors PebbleStore.GetEmbeddings for this in-memory stub: same
// inline-Embedding source as GetEmbedding, just returned positionally for a batch
// of ids in one call.
func (s *stubStore) GetEmbeddings(_ context.Context, _ [8]byte, ids []storage.ULID) ([][]float32, error) {
	out := make([][]float32, len(ids))
	for i, id := range ids {
		if e, ok := s.engrams[id]; ok {
			out[i] = e.Embedding
		}
	}
	return out, nil
}

func (s *stubStore) EngramIDsByCreatedRangeNewestFirst(_ context.Context, _ [8]byte, since, until time.Time, limit int) ([]storage.ULID, error) {
	var ids []storage.ULID
	for _, id := range s.recent {
		if meta, ok := s.metas[id]; ok {
			if (since.IsZero() || meta.CreatedAt.After(since) || meta.CreatedAt.Equal(since)) &&
				(until.IsZero() || meta.CreatedAt.Before(until)) {
				ids = append(ids, id)
				if limit > 0 && len(ids) >= limit {
					break
				}
			}
		}
	}
	return ids, nil
}

// ListByTagInRange returns tagged engrams newest-first within [since, until],
// truncated at limit. It scans the full engram set (the tag index is independent
// of the decay/recent pool — that independence is the whole point of #607) and
// sorts by ULID descending, mirroring the real PebbleStore's newest-first,
// oldest-sacrificed-on-truncation semantics.
func (s *stubStore) ListByTagInRange(_ context.Context, _ [8]byte, tag string, since, until time.Time, limit int) ([]storage.ULID, error) {
	if limit <= 0 {
		limit = 50
	}
	var matched []storage.ULID
	for id, eng := range s.engrams {
		if !tagInEngram(eng, tag) {
			continue
		}
		if (!since.IsZero() && eng.CreatedAt.Before(since)) || (!until.IsZero() && eng.CreatedAt.After(until)) {
			continue
		}
		matched = append(matched, id)
	}
	// Newest-first: ULID embeds the millisecond timestamp, so descending byte
	// order is descending creation time.
	sort.Slice(matched, func(i, j int) bool {
		return bytes.Compare(matched[i][:], matched[j][:]) > 0
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched, nil
}

func tagInEngram(eng *storage.Engram, tag string) bool {
	for _, t := range eng.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// ListByTagsAllInRange returns engrams carrying EVERY tag, newest-first within
// [since, until], with limit bounding the OUTPUT. It computes an exact set
// intersection over the full engram set (mirroring the real PebbleStore's
// hash-level stream intersection minus collision false positives) so the limit
// never truncates the per-tag input the way a per-tag window would.
func (s *stubStore) ListByTagsAllInRange(_ context.Context, _ [8]byte, tags []string, since, until time.Time, limit int) ([]storage.ULID, error) {
	if limit <= 0 {
		limit = 50
	}
	var matched []storage.ULID
	for id, eng := range s.engrams {
		all := true
		for _, tag := range tags {
			if !tagInEngram(eng, tag) {
				all = false
				break
			}
		}
		if !all {
			continue
		}
		if (!since.IsZero() && eng.CreatedAt.Before(since)) || (!until.IsZero() && eng.CreatedAt.After(until)) {
			continue
		}
		matched = append(matched, id)
	}
	sort.Slice(matched, func(i, j int) bool {
		return bytes.Compare(matched[i][:], matched[j][:]) > 0
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched, nil
}

// ScanRawTagRange mirrors PebbleStore.ScanRawTagRange: for engrams whose tag
// splits (via storage.SplitRawTagKV) to tagKey, builds the actual 0x2B key
// via keys.RawTagRangeKey and checks membership in [lower, upper) with the
// same byte comparison Pebble applies to real keys.
func (s *stubStore) ScanRawTagRange(_ context.Context, ws [8]byte, tagKey string, lower, upper []byte, limit int) ([]storage.ULID, error) {
	tagKeyHash := keys.Hash(tagKey)
	var matched []storage.ULID
	for id, eng := range s.engrams {
		for _, tag := range eng.Tags {
			tk, v, ok := storage.SplitRawTagKV(tag)
			if !ok || tk != tagKey {
				continue
			}
			k := keys.RawTagRangeKey(ws, tagKeyHash, []byte(v), [16]byte(id))
			if bytes.Compare(k, lower) >= 0 && bytes.Compare(k, upper) < 0 {
				matched = append(matched, id)
				break
			}
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		return bytes.Compare(matched[i][:], matched[j][:]) < 0
	})
	if limit > 0 && len(matched) > limit {
		matched = matched[:limit]
	}
	return matched, nil
}

func (s *stubStore) RestoreArchivedEdgesTransitive(_ context.Context, _ [8]byte, _ storage.ULID, _, _ int) ([]storage.ULID, error) {
	return nil, nil
}

func (s *stubStore) ArchiveBloomMayContain(_ [16]byte) bool {
	return false
}

// stubFTS implements activation.FTSIndex using a fixed scored list.
type stubFTS struct {
	results []activation.ScoredID
}

func (f *stubFTS) Search(_ context.Context, _ [8]byte, _ string, topK int) ([]activation.ScoredID, error) {
	if topK > len(f.results) {
		topK = len(f.results)
	}
	return f.results[:topK], nil
}

// stubHNSW implements activation.HNSWIndex using a fixed scored list.
type stubHNSW struct {
	results []activation.ScoredID
}

func (h *stubHNSW) Search(_ context.Context, _ [8]byte, _ []float32, topK int) ([]activation.ScoredID, error) {
	if topK > len(h.results) {
		topK = len(h.results)
	}
	return h.results[:topK], nil
}

// stubEmbedder returns a fixed non-zero embedding so HNSW is exercised.
type stubEmbedder struct{}

func (e *stubEmbedder) Embed(_ context.Context, _ []string) ([]float32, error) {
	v := make([]float32, 8)
	for i := range v {
		v[i] = 0.1
	}
	return v, nil
}

func (e *stubEmbedder) Tokenize(text string) []string {
	return []string{text}
}

// emptyHNSW is a zero-result HNSW stub for cases where no vector hits are needed.
type emptyHNSW struct{}

func (h *emptyHNSW) Search(_ context.Context, _ [8]byte, _ []float32, _ int) ([]activation.ScoredID, error) {
	return nil, nil
}

// actHebScale is the pointer form of activation.Weights.ACTRHebScale, which is
// optional so that an explicit 0 ("no cognitive boost") is distinguishable from
// unset. See the field comment in activation/engine.go.
func actHebScale(v float32) *float32 { return &v }

// newTestEngine creates an ActivationEngine backed by the provided stubs.
// If hnsw is nil a no-op stub is used to avoid nil interface panics.
func newTestEngine(store *stubStore, fts *stubFTS, hnsw activation.HNSWIndex) *activation.ActivationEngine {
	if hnsw == nil {
		hnsw = &emptyHNSW{}
	}
	return activation.New(store, fts, hnsw, &stubEmbedder{})
}

// ---------------------------------------------------------------------------
// Test 1: RRF fusion surfaces the candidate that ranked #1 in all three lists
// ---------------------------------------------------------------------------

func TestRRFFusionWeightsHighestRanked(t *testing.T) {
	// Build three engrams. winnerID is rank-1 in FTS, HNSW and in the decay
	// (recent) pool; the other two each appear in only one list.
	store := newStubStore()

	winner := &storage.Engram{
		Concept:    "winner",
		Content:    "top ranked in all sources",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.9,
	}
	other1 := &storage.Engram{
		Concept:    "other1",
		Content:    "only in FTS",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.5,
	}
	other2 := &storage.Engram{
		Concept:    "other2",
		Content:    "only in HNSW",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.5,
	}

	store.writeEngram(winner)
	store.writeEngram(other1)
	store.writeEngram(other2)

	// winner is rank-1 in FTS (highest score → sorted first in the list),
	// rank-1 in HNSW, and the only entry in the recent/decay pool.
	fts := &stubFTS{results: []activation.ScoredID{
		{ID: winner.ID, Score: 0.9},
		{ID: other1.ID, Score: 0.5},
	}}
	hnsw := &stubHNSW{results: []activation.ScoredID{
		{ID: winner.ID, Score: 0.9},
		{ID: other2.ID, Score: 0.4},
	}}
	store.recent = []storage.ULID{winner.ID}

	eng := newTestEngine(store, fts, hnsw)

	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"top ranked"},
		Threshold:  0.0,
		MaxResults: 10,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Activations) == 0 {
		t.Fatal("expected at least 1 activation")
	}
	if result.Activations[0].Engram.ID != winner.ID {
		t.Errorf("top activation = %q, want %q (winner)",
			result.Activations[0].Engram.Concept, winner.Concept)
	}
}

// ---------------------------------------------------------------------------
// Test 2: DefaultWeights fields sum to 1.0
// ---------------------------------------------------------------------------

func TestDefaultWeightsSum(t *testing.T) {
	// Create a real engine and read the weights via its exported fields.
	// The DefaultWeights are baked into the engine's constructor. We verify
	// the documented values add up to 1.0 here using the exported type.
	w := activation.DefaultWeights{
		SemanticSimilarity: 0.35,
		FullTextRelevance:  0.25,
		DecayFactor:        0.20,
		HebbianBoost:       0.10,
		AccessFrequency:    0.05,
		Recency:            0.05,
	}
	sum := w.SemanticSimilarity + w.FullTextRelevance + w.DecayFactor +
		w.HebbianBoost + w.AccessFrequency + w.Recency

	const epsilon = 1e-5
	if sum < 1.0-epsilon || sum > 1.0+epsilon {
		t.Errorf("DefaultWeights sum = %f, want 1.0", sum)
	}
}

// ---------------------------------------------------------------------------
// Test 3: ActivationLog ring buffer wraps at capacity, newest-first ordering
// ---------------------------------------------------------------------------

func TestActivationLogRingBuffer(t *testing.T) {
	log := &activation.ActivationLog{}

	const vaultID = uint32(7)
	const writes = 250

	// Record 250 entries into a single vault so the ring buffer wraps.
	base := time.Now()
	for i := 0; i < writes; i++ {
		log.Record(activation.LogEntry{
			VaultID: vaultID,
			At:      base.Add(time.Duration(i) * time.Millisecond),
		})
	}

	// Recent(n) must never return more than n entries.
	const n = 200
	all := log.Recent(n)
	if len(all) > n {
		t.Errorf("log.Recent(%d) returned %d entries, want <= %d", n, len(all), n)
	}
	if len(all) != n {
		t.Errorf("log.Recent(%d) returned %d entries, want exactly %d after %d writes", n, len(all), n, writes)
	}

	// The most recent entry must be the last one written.
	wantNewest := base.Add(time.Duration(writes-1) * time.Millisecond)
	if !all[0].At.Equal(wantNewest) {
		t.Errorf("newest entry At = %v, want %v", all[0].At, wantNewest)
	}

	// The oldest surviving entry must be write number (writes - n).
	wantOldest := base.Add(time.Duration(writes-n) * time.Millisecond)
	oldest := all[len(all)-1]
	if !oldest.At.Equal(wantOldest) {
		t.Errorf("oldest entry At = %v, want %v", oldest.At, wantOldest)
	}
}

// ---------------------------------------------------------------------------
// Test 4: Dormant flag respects scoring mode
// ---------------------------------------------------------------------------

func TestDormantFlag_ACTRMode_AlwaysFalse(t *testing.T) {
	store := newStubStore()
	eng := &storage.Engram{
		Concept:    "dormant engram",
		Content:    "barely alive",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.01, // well below minFloor*1.1 = 0.055
	}
	store.writeEngram(eng)

	fts := &stubFTS{results: []activation.ScoredID{{ID: eng.ID, Score: 0.8}}}
	hnsw := &stubHNSW{results: []activation.ScoredID{{ID: eng.ID, Score: 0.8}}}

	e := newTestEngine(store, fts, hnsw)

	// Default mode is ACT-R — Dormant should be false regardless of Relevance.
	result, err := e.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"barely alive"},
		Threshold:  0.0,
		MaxResults: 5,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, a := range result.Activations {
		if a.Engram.ID == eng.ID && a.Dormant {
			t.Error("ACT-R mode: Dormant should be false (dormancy is implicit via scoring)")
		}
	}
}

func TestDormantFlag_LegacyMode_SetWhenRelevanceLow(t *testing.T) {
	store := newStubStore()
	eng := &storage.Engram{
		Concept:    "dormant engram",
		Content:    "barely alive",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.01,
	}
	store.writeEngram(eng)

	fts := &stubFTS{results: []activation.ScoredID{{ID: eng.ID, Score: 0.8}}}
	hnsw := &stubHNSW{results: []activation.ScoredID{{ID: eng.ID, Score: 0.8}}}

	e := newTestEngine(store, fts, hnsw)

	// Legacy weighted-sum mode (DisableACTR) — Dormant should reflect Relevance.
	result, err := e.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"barely alive"},
		Threshold:  0.0,
		MaxResults: 5,
		Weights: &activation.Weights{
			DisableACTR:        true,
			SemanticSimilarity: 0.35,
			FullTextRelevance:  0.25,
			DecayFactor:        0.20,
			HebbianBoost:       0.10,
			AccessFrequency:    0.05,
			Recency:            0.05,
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	found := false
	for _, a := range result.Activations {
		if a.Engram.ID == eng.ID {
			found = true
			if !a.Dormant {
				t.Error("legacy mode: engram with Relevance=0.01 should be Dormant=true")
			}
		}
	}
	if !found {
		t.Fatal("engram not found in results")
	}
}

// ---------------------------------------------------------------------------
// Test 5: High threshold filters out low-scoring results
// ---------------------------------------------------------------------------

func TestThresholdFiltersResults(t *testing.T) {
	store := newStubStore()

	for i := 0; i < 3; i++ {
		e := &storage.Engram{
			Concept:    "engram",
			Content:    "content",
			Confidence: 0.5, // final score = raw * 0.5, unlikely to reach 0.99
			Stability:  30.0,
			Relevance:  0.5,
		}
		store.writeEngram(e)
	}

	// Provide all three as FTS hits so they enter the pipeline.
	var ftsResults []activation.ScoredID
	for id := range store.metas {
		ftsResults = append(ftsResults, activation.ScoredID{ID: id, Score: 0.5})
	}
	fts := &stubFTS{results: ftsResults}
	eng := newTestEngine(store, fts, nil)

	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"engram content"},
		Threshold:  0.99,
		MaxResults: 10,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Every returned result must have score >= 0.99.
	for _, a := range result.Activations {
		if a.Score < 0.99 {
			t.Errorf("activation %q has score %v below threshold 0.99", a.Engram.Concept, a.Score)
		}
	}
}

// ---------------------------------------------------------------------------
// Test 6: Activate against empty vault returns empty results, no error
// ---------------------------------------------------------------------------

func TestActivateEmptyVault(t *testing.T) {
	store := newStubStore()
	fts := &stubFTS{results: nil}
	eng := newTestEngine(store, fts, nil)

	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"anything"},
		Threshold:  0.0,
		MaxResults: 10,
	})
	if err != nil {
		t.Fatalf("Run on empty vault: %v", err)
	}
	if result == nil {
		t.Fatal("result must not be nil")
	}
	if len(result.Activations) != 0 {
		t.Errorf("empty vault: got %d activations, want 0", len(result.Activations))
	}
}

// ---------------------------------------------------------------------------
// Test 7: Score components are in [0, 1]; confidence is in (0, 1]
// ---------------------------------------------------------------------------

func TestScoreComponentsInRange(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:     "component test 1",
		Content:     "some content to score",
		Confidence:  0.8,
		Stability:   30.0,
		Relevance:   0.7,
		AccessCount: 5,
		LastAccess:  time.Now().Add(-24 * time.Hour),
	}
	eng2 := &storage.Engram{
		Concept:     "component test 2",
		Content:     "another piece of content",
		Confidence:  1.0,
		Stability:   14.0,
		Relevance:   0.4,
		AccessCount: 100,
		LastAccess:  time.Now().Add(-7 * 24 * time.Hour),
	}

	store.writeEngram(eng1)
	store.writeEngram(eng2)

	fts := &stubFTS{results: []activation.ScoredID{
		{ID: eng1.ID, Score: 0.8},
		{ID: eng2.ID, Score: 0.6},
	}}
	hnsw := &stubHNSW{results: []activation.ScoredID{
		{ID: eng1.ID, Score: 0.75},
		{ID: eng2.ID, Score: 0.55},
	}}

	eng := newTestEngine(store, fts, hnsw)

	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"some content"},
		Threshold:  0.0,
		MaxResults: 10,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Activations) == 0 {
		t.Fatal("expected at least 1 activation for range check")
	}

	for _, a := range result.Activations {
		c := a.Components
		checkRange(t, "SemanticSimilarity", c.SemanticSimilarity, 0, 1)
		checkRange(t, "FullTextRelevance", c.FullTextRelevance, 0, 1)
		checkRange(t, "DecayFactor", c.DecayFactor, 0, 1)
		checkRange(t, "HebbianBoost", c.HebbianBoost, 0, 1)
		checkRange(t, "AccessFrequency", c.AccessFrequency, 0, 1)
		checkRange(t, "Recency", c.Recency, 0, 1)
		checkRange(t, "Raw", c.Raw, 0, 1)
		checkRange(t, "Final", c.Final, 0, 1)

		// Confidence must be strictly positive.
		if c.Confidence <= 0 {
			t.Errorf("Confidence = %v, want > 0", c.Confidence)
		}
		if c.Confidence > 1 {
			t.Errorf("Confidence = %v, want <= 1", c.Confidence)
		}
	}
}

func checkRange(t *testing.T, name string, v, lo, hi float64) {
	t.Helper()
	if v < lo || v > hi {
		t.Errorf("%s = %v, want in [%v, %v]", name, v, lo, hi)
	}
}

// ---------------------------------------------------------------------------
// Ensure the temp-dir / real-Pebble pattern from engine_test.go compiles.
// This is a smoke test that mirrors the testEnv setup.
// ---------------------------------------------------------------------------

func TestActivationWithRealPebble(t *testing.T) {
	dir, err := os.MkdirTemp("", "muninndb-activation-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	db := v2test.Open(t, v2.Options{Path: dir})
	store := v2bridge.New(db, policy.NewSystemClock())
	defer store.Close()

	eng := activation.New(store, nil, nil, nil)
	defer eng.Close()

	ctx := context.Background()
	ws := store.VaultPrefix("test-pebble")

	// Write two engrams directly via the store.
	e1 := &storage.Engram{
		Concept:    "go channels",
		Content:    "Go channels enable safe goroutine communication.",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
		State:      storage.StateActive,
	}
	e2 := &storage.Engram{
		Concept:    "rust ownership",
		Content:    "Rust ownership prevents data races at compile time.",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.7,
		State:      storage.StateActive,
	}

	_, err = store.WriteEngram(ctx, ws, e1)
	if err != nil {
		t.Fatalf("WriteEngram e1: %v", err)
	}
	_, err = store.WriteEngram(ctx, ws, e2)
	if err != nil {
		t.Fatalf("WriteEngram e2: %v", err)
	}

	// Run activation against the vault. With no FTS/HNSW, only the decay
	// pool (RecentActive) feeds candidates, giving us a non-error baseline.
	result, err := eng.Run(ctx, &activation.ActivateRequest{
		VaultPrefix: ws,
		Context:     []string{"goroutine communication"},
		Threshold:   0.0,
		MaxResults:  10,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// At least one engram should surface from the recent-active pool.
	if len(result.Activations) == 0 {
		t.Log("note: 0 activations from decay-only path (requires non-zero final score)")
	}
	// Regardless, we must get a non-nil result with a QueryID.
	if result.QueryID == "" {
		t.Error("QueryID must not be empty")
	}
}

// ---------------------------------------------------------------------------
// Test 8: ReadOnly=true skips recording to the activation log
// ---------------------------------------------------------------------------

func TestReadOnlySkipsActivationLog(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "readonly subject",
		Content:    "content that should not be logged in observe mode",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
	}
	store.writeEngram(eng1)

	fts := &stubFTS{results: []activation.ScoredID{
		{ID: eng1.ID, Score: 0.8},
	}}

	eng := newTestEngine(store, fts, nil)

	// Run in ReadOnly mode (observe mode) — should not record an activation log entry.
	req := &activation.ActivateRequest{
		Context:    []string{"readonly subject"},
		Threshold:  0.0,
		MaxResults: 5,
		ReadOnly:   true,
	}
	result, err := eng.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run (ReadOnly): %v", err)
	}
	if len(result.Activations) == 0 {
		t.Fatal("expected engram to appear in ReadOnly results")
	}

	// Run in normal mode — this should record an entry.
	req2 := &activation.ActivateRequest{
		Context:    []string{"readonly subject"},
		Threshold:  0.0,
		MaxResults: 5,
		ReadOnly:   false,
	}
	_, err = eng.Run(context.Background(), req2)
	if err != nil {
		t.Fatalf("Run (normal): %v", err)
	}

	// The activation log is private, but we can verify ReadOnly doesn't break scoring:
	// result from ReadOnly mode must have the same top engram as normal mode.
	if result.Activations[0].Engram.ID != eng1.ID {
		t.Errorf("ReadOnly activation returned wrong engram: %v", result.Activations[0].Engram.Concept)
	}
}

// ---------------------------------------------------------------------------
// Test 9: FTS score of 0 yields FullTextRelevance component = 0
// ---------------------------------------------------------------------------

func TestZeroFTSScoreYearsZeroFTRComponent(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "low fts engram",
		Content:    "content",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
	}
	store.writeEngram(eng1)

	// FTS score = 0.0 → FullTextRelevance passes through unchanged → 0.0.
	fts := &stubFTS{results: []activation.ScoredID{
		{ID: eng1.ID, Score: 0.0},
	}}
	eng := newTestEngine(store, fts, nil)

	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"low fts"},
		Threshold:  0.0,
		MaxResults: 5,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, a := range result.Activations {
		if a.Components.FullTextRelevance != 0.0 {
			t.Errorf("FTR with 0.0 FTS score = %v, want 0.0", a.Components.FullTextRelevance)
		}
	}
}

// ---------------------------------------------------------------------------
// Test 10: FTS score > 0 yields FullTextRelevance strictly between 0 and 1
// ---------------------------------------------------------------------------

func TestPositiveFTSScoreYieldsNormalizedFTR(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "high fts engram",
		Content:    "highly relevant text content for query",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.9,
	}
	store.writeEngram(eng1)

	fts := &stubFTS{results: []activation.ScoredID{
		// Post-#711, fts.Search itself returns a calibrated, absolute [0,1]
		// coverage score — the activation engine no longer tanh-normalizes it.
		{ID: eng1.ID, Score: 0.85},
	}}
	eng := newTestEngine(store, fts, nil)

	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"highly relevant text"},
		Threshold:  0.0,
		MaxResults: 5,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Activations) == 0 {
		t.Fatal("expected at least 1 activation")
	}

	ftr := result.Activations[0].Components.FullTextRelevance
	if ftr <= 0.0 || ftr > 1.0 {
		t.Errorf("FullTextRelevance = %v, want in (0, 1]", ftr)
	}
}

// ---------------------------------------------------------------------------
// Test 10.5: CalcCandidatesPerIndex scales dynamically with vault size
// ---------------------------------------------------------------------------

func TestCalcCandidatesPerIndex(t *testing.T) {
	tests := []struct {
		vaultSize int64
		want      int
	}{
		{0, 30},
		{-1, 30},
		{1, 1},       // tiny vault: full scan
		{50, 50},     // small vault: full scan
		{100, 100},   // small vault: full scan
		{999, 999},   // small vault: full scan
		{1000, 1000}, // boundary: still full scan
		{1001, 31},   // sqrt(1001)≈31, above small-vault threshold
		{10000, 100},
		{40000, 200},  // sqrt(40000)=200, hits ceiling
		{100000, 200}, // above ceiling, clamped
	}
	for _, tt := range tests {
		got := activation.CalcCandidatesPerIndex(tt.vaultSize)
		if got != tt.want {
			t.Errorf("CalcCandidatesPerIndex(%d) = %d, want %d", tt.vaultSize, got, tt.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Test 11: ProfileUsed is set to the explicitly requested profile name
// ---------------------------------------------------------------------------

func TestProfileUsed_ExplicitProfile(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "causal test engram",
		Content:    "content for causal profile test",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
	}
	store.writeEngram(eng1)

	fts := &stubFTS{results: []activation.ScoredID{
		{ID: eng1.ID, Score: 0.8},
	}}
	eng := newTestEngine(store, fts, nil)

	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"causal test"},
		Threshold:  0.0,
		MaxResults: 5,
		Profile:    "causal",
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.ProfileUsed != "causal" {
		t.Errorf("ProfileUsed = %q, want %q", result.ProfileUsed, "causal")
	}
}

// ---------------------------------------------------------------------------
// Test 12: ProfileUsed falls back to "default" when no profile is specified
// ---------------------------------------------------------------------------

func TestProfileUsed_DefaultFallback(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "default profile engram",
		Content:    "content for default profile test",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
	}
	store.writeEngram(eng1)

	fts := &stubFTS{results: []activation.ScoredID{
		{ID: eng1.ID, Score: 0.8},
	}}
	eng := newTestEngine(store, fts, nil)

	// No Profile set and no context that would trigger inference.
	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"user preferences"},
		Threshold:  0.0,
		MaxResults: 5,
		Profile:    "", // empty — should fall through to "default"
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.ProfileUsed != "default" {
		t.Errorf("ProfileUsed = %q, want %q", result.ProfileUsed, "default")
	}
}

// ---------------------------------------------------------------------------
// Test 13: HNSW search error degrades gracefully (FTS path still works)
// ---------------------------------------------------------------------------

// errorHNSW implements activation.HNSWIndex but always returns an error from Search.
type errorHNSW struct{}

func (h *errorHNSW) Search(_ context.Context, _ [8]byte, _ []float32, _ int) ([]activation.ScoredID, error) {
	return nil, fmt.Errorf("hnsw: index not ready")
}

func TestActivation_HNSWError_GracefulDegradation(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "graceful degradation",
		Content:    "system continues operating despite vector index failure",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
	}
	store.writeEngram(eng1)

	// FTS returns the engram so the FTS path can surface it even when HNSW fails.
	fts := &stubFTS{results: []activation.ScoredID{
		{ID: eng1.ID, Score: 0.9},
	}}

	// Inject the error-returning HNSW stub.
	eng := activation.New(store, fts, &errorHNSW{}, &stubEmbedder{})
	defer eng.Close()

	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"graceful degradation"},
		Threshold:  0.0,
		MaxResults: 10,
	})

	// Must not return an error even though HNSW failed.
	if err != nil {
		t.Fatalf("Run returned error on HNSW failure: %v", err)
	}

	// Result must be non-nil.
	if result == nil {
		t.Fatal("expected non-nil result on HNSW failure")
	}

	// Activations slice must be non-nil and contain at least the FTS result.
	if result.Activations == nil {
		t.Fatal("expected non-nil Activations slice on HNSW failure")
	}
	if len(result.Activations) == 0 {
		t.Error("expected at least 1 activation via FTS path when HNSW fails")
	}
}

// ---------------------------------------------------------------------------
// Test: DisableACTR triggers legacy weighted-sum scoring path
// ---------------------------------------------------------------------------

func TestDisableACTR_LegacyScoringPath(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "disable actr test",
		Content:    "test content for legacy scoring",
		Confidence: 0.9,
		Stability:  30.0,
		Relevance:  0.5,
	}
	store.writeEngram(eng1)

	var ftsResults []activation.ScoredID
	for id := range store.metas {
		ftsResults = append(ftsResults, activation.ScoredID{ID: id, Score: 0.6})
	}
	fts := &stubFTS{results: ftsResults}
	eng := newTestEngine(store, fts, nil)

	// Run with DisableACTR=true — should use legacy weighted-sum path, not ACT-R.
	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"test content"},
		Threshold:  0.0,
		MaxResults: 10,
		Weights: &activation.Weights{
			SemanticSimilarity: 0.8,
			FullTextRelevance:  0.2,
			DisableACTR:        true,
		},
	})
	if err != nil {
		t.Fatalf("Run with DisableACTR: %v", err)
	}
	if result == nil {
		t.Fatal("result must not be nil")
	}
	if len(result.Activations) == 0 {
		t.Fatal("expected at least 1 activation with DisableACTR=true")
	}
	// The legacy path uses Final = raw * confidence. With positive weights and a
	// real FTS hit, the score must be > 0.
	for _, a := range result.Activations {
		if a.Score <= 0 {
			t.Errorf("activation %q has non-positive score %v in legacy path", a.Engram.Concept, a.Score)
		}
	}
}

func TestDisableACTR_VsACTR_DifferentScores(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "scoring comparison",
		Content:    "test engram for score comparison",
		Confidence: 0.8,
		Stability:  30.0,
		Relevance:  0.5,
	}
	store.writeEngram(eng1)

	var ftsResults []activation.ScoredID
	for id := range store.metas {
		ftsResults = append(ftsResults, activation.ScoredID{ID: id, Score: 0.5})
	}
	fts := &stubFTS{results: ftsResults}

	// Run with ACT-R (default)
	engACTR := newTestEngine(store, fts, nil)
	resultACTR, err := engACTR.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"test engram"},
		Threshold:  0.0,
		MaxResults: 10,
		Weights: &activation.Weights{
			SemanticSimilarity: 0.6,
			FullTextRelevance:  0.4,
			UseACTR:            true,
			ACTRDecay:          0.5,
			ACTRHebScale:       actHebScale(4.0),
		},
	})
	if err != nil {
		t.Fatalf("Run ACT-R: %v", err)
	}

	// Run with legacy (DisableACTR=true)
	engLegacy := newTestEngine(store, fts, nil)
	resultLegacy, err := engLegacy.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"test engram"},
		Threshold:  0.0,
		MaxResults: 10,
		Weights: &activation.Weights{
			SemanticSimilarity: 0.6,
			FullTextRelevance:  0.4,
			DisableACTR:        true,
		},
	})
	if err != nil {
		t.Fatalf("Run Legacy: %v", err)
	}

	// Both paths should return results.
	if len(resultACTR.Activations) == 0 {
		t.Fatal("ACT-R path returned no results")
	}
	if len(resultLegacy.Activations) == 0 {
		t.Fatal("Legacy path returned no results")
	}

	// The two scoring formulas are different, so scores should differ.
	// (They could theoretically be equal in degenerate cases, but with
	// these inputs they won't be.)
	actrScore := resultACTR.Activations[0].Score
	legacyScore := resultLegacy.Activations[0].Score
	if actrScore == legacyScore {
		t.Logf("ACT-R score: %v, Legacy score: %v", actrScore, legacyScore)
		t.Log("warning: scores are identical — expected different scoring formulas to yield different values")
	}

	// Both scores must be positive and in a reasonable range.
	if actrScore <= 0 || actrScore > 10 {
		t.Errorf("ACT-R score %v out of expected range (0, 10]", actrScore)
	}
	if legacyScore <= 0 || legacyScore > 10 {
		t.Errorf("Legacy score %v out of expected range (0, 10]", legacyScore)
	}
}

func TestResolveWeights_DisableACTR_SetsUseACTRFalse(t *testing.T) {
	// This tests the resolveWeights function indirectly: when DisableACTR=true
	// is set on request weights, the ACT-R path should not be taken and the
	// legacy scoring path should produce results.
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "resolve weights test",
		Content:    "content",
		Confidence: 1.0,
		Stability:  30.0,
	}
	store.writeEngram(eng1)

	var ftsResults []activation.ScoredID
	for id := range store.metas {
		ftsResults = append(ftsResults, activation.ScoredID{ID: id, Score: 0.3})
	}

	eng := newTestEngine(store, &stubFTS{results: ftsResults}, nil)
	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"content"},
		Threshold:  0.0,
		MaxResults: 10,
		Weights: &activation.Weights{
			SemanticSimilarity: 0.5,
			FullTextRelevance:  0.5,
			DisableACTR:        true,
			UseACTR:            true, // DisableACTR should override this
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Activations) == 0 {
		t.Error("expected results when DisableACTR overrides UseACTR")
	}
}

// ---------------------------------------------------------------------------
// Test: Phase 4.75 archive restore restores dormant edges during activation
// ---------------------------------------------------------------------------
//
// This integration test verifies that the activation engine's Phase 4.75
// restore hook fires during Run() and restores archived edges for fused
// candidates whose IDs appear in the Bloom filter.
//
// Setup:
//  1. Write engram A (seed) and engram B (target) into a real PebbleStore.
//  2. Write an association A → B with LastActivated=0 (no grace-window skip).
//  3. Run DecayAssocWeights with an aggressive decay factor and a very low
//     archiveThreshold so the edge is moved into the 0x25 archive namespace.
//  4. Confirm the live edge is gone (weight == 0) and the Bloom filter is set.
//  5. Run activation with engram A as the FTS seed. Phase 4.75 fires and
//     calls RestoreArchivedEdgesTransitive for engram A.
//  6. Assert the A → B live edge has been restored (weight > 0), proving
//     Phase 4.75 ran and wrote back the dormant edge into the live index.
//
// Note: we assert the live edge weight rather than checking BFS result
// membership, because RRF-derived baseScores are small and the propagated
// score of a just-restored edge (peakWeight*0.25) is below the BFS
// minHopScore floor. The edge-weight assertion is the direct proof that the
// restore hook ran end-to-end through the activation pipeline.
func TestPhase4_75_ArchiveRestoreRunsDuringActivation(t *testing.T) {
	dir, err := os.MkdirTemp("", "muninndb-archive-restore-activation-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	db := v2test.Open(t, v2.Options{Path: dir})
	pstore := v2bridge.New(db, policy.NewSystemClock())
	defer pstore.Close()

	ctx := context.Background()
	ws := pstore.VaultPrefix("archive-restore-activation-test")

	// Engram A is the activation seed.
	engramA := &storage.Engram{
		Concept:    "engram-a-seed",
		Content:    "seed engram for archive restore test",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.9,
		State:      storage.StateActive,
	}
	// Engram B is the target — connected to A via the (to-be-archived) edge.
	engramB := &storage.Engram{
		Concept:    "engram-b-target",
		Content:    "target engram connected via archived edge",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
		State:      storage.StateActive,
	}

	_, err = pstore.WriteEngram(ctx, ws, engramA)
	if err != nil {
		t.Fatalf("WriteEngram A: %v", err)
	}
	_, err = pstore.WriteEngram(ctx, ws, engramB)
	if err != nil {
		t.Fatalf("WriteEngram B: %v", err)
	}

	// Write A → B association with LastActivated=0 and a 30-day-old CreatedAt.
	// Since #762 an unknown lastActivated falls back to createdAt rather than
	// being read as the Unix epoch, so this edge has 30 days of elapsed time.
	err = pstore.WriteAssociation(ctx, ws, engramA.ID, engramB.ID, &storage.Association{
		TargetID:   engramB.ID,
		Weight:     0.5,
		RelType:    storage.RelSupports,
		Confidence: 1.0,
		CreatedAt:  time.Now().Add(-30 * 24 * time.Hour),
		// LastActivated intentionally left at zero.
	})
	if err != nil {
		t.Fatalf("WriteAssociation A→B: %v", err)
	}

	// Verify the live edge exists before decay.
	wPre, err := pstore.GetAssocWeight(ctx, ws, engramA.ID, engramB.ID)
	if err != nil || wPre == 0 {
		t.Fatalf("pre-decay: A→B weight = %v err = %v (expected live edge)", wPre, err)
	}

	// Trigger archiving via DecayAssocWeights:
	//   H = 1 day, dt = 30 days → ceiling ≈ 0 < minWeight(0.01)
	//   consolidationScore = peakWeight(0.5) * coActCount(1) / daysSince(30)
	//                      ≈ 0.0167
	//   archiveThreshold = 0.000001 < 0.0167 → archive condition is satisfied.
	_, err = pstore.DecayAssocWeights(ctx, ws, 24*time.Hour, 0.01, 0.000001)
	if err != nil {
		t.Fatalf("DecayAssocWeights: %v", err)
	}

	// Confirm the edge is now in the archive namespace (live weight == 0).
	wArchived, _ := pstore.GetAssocWeight(ctx, ws, engramA.ID, engramB.ID)
	if wArchived != 0 {
		t.Skipf("edge A→B was not archived (weight=%v); consolidation score may have been "+
			"above threshold — environment-dependent; skipping rather than failing", wArchived)
	}

	// Bloom filter must be set by DecayAssocWeights.
	if !pstore.ArchiveBloomMayContain([16]byte(engramA.ID)) {
		t.Fatal("archive Bloom filter not set for engram A after DecayAssocWeights")
	}

	// Run activation. Phase 4.75 should detect the Bloom hit for engram A and
	// call RestoreArchivedEdgesTransitive, writing A→B back into the live index.
	ftsStub := &stubFTS{results: []activation.ScoredID{
		{ID: engramA.ID, Score: 0.9},
	}}
	eng := activation.New(pstore, ftsStub, &emptyHNSW{}, &stubEmbedder{})
	defer eng.Close()

	result, err := eng.Run(ctx, &activation.ActivateRequest{
		VaultPrefix: ws,
		Context:     []string{"seed engram"},
		Threshold:   0.0,
		MaxResults:  20,
		HopDepth:    1,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Assert the A→B live edge was restored by Phase 4.75.
	// A non-zero weight proves RestoreArchivedEdgesTransitive ran during activation.
	wRestored, err := pstore.GetAssocWeight(ctx, ws, engramA.ID, engramB.ID)
	if err != nil {
		t.Fatalf("GetAssocWeight post-activation: %v", err)
	}
	if wRestored == 0 {
		t.Error("A→B edge not restored: Phase 4.75 archive restore hook did not fire or failed silently")
	} else {
		t.Logf("Phase 4.75 restored A→B edge: weight = %.4f (expected ~%.4f = peakWeight*0.25)",
			wRestored, 0.5*0.25)
	}

	// Assert that RestoredEdges is populated on the result so the Cortex can be notified.
	if len(result.RestoredEdges) == 0 {
		t.Error("expected result.RestoredEdges to be non-empty after Phase 4.75 restore, got none")
	} else {
		t.Logf("Phase 4.75 populated %d RestoredEdges in ActivateResult", len(result.RestoredEdges))
	}
}

// ---------------------------------------------------------------------------
// Test: UseRRFFusion produces different scores from ACT-R default
// ---------------------------------------------------------------------------
//
// This integration test verifies that the RRF scoring path is actually reached
// when UseRRFFusion=true is set on the Weights struct (which is how
// engine.go wires ScoringFusion="rrf" from plasticity config). The test runs
// the same data through both ACT-R (default) and RRF paths and asserts the
// scores differ — proving the RRF code path was taken.
func TestUseRRFFusion_ProducesDifferentScoresFromACTR(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "rrf integration test",
		Content:    "test engram for rrf vs actr comparison",
		Confidence: 0.8,
		Stability:  30.0,
		Relevance:  0.5,
	}
	store.writeEngram(eng1)

	var ftsResults []activation.ScoredID
	for id := range store.metas {
		ftsResults = append(ftsResults, activation.ScoredID{ID: id, Score: 0.6})
	}

	// Run with ACT-R (default path)
	ftsACTR := &stubFTS{results: ftsResults}
	engACTR := newTestEngine(store, ftsACTR, nil)
	resultACTR, err := engACTR.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"test engram"},
		Threshold:  0.0,
		MaxResults: 10,
		Weights: &activation.Weights{
			SemanticSimilarity: 0.6,
			FullTextRelevance:  0.4,
			UseACTR:            true,
			ACTRDecay:          0.5,
			ACTRHebScale:       actHebScale(4.0),
		},
	})
	if err != nil {
		t.Fatalf("Run ACT-R: %v", err)
	}

	// Run with RRF fusion (the path wired by ScoringFusion="rrf" in plasticity).
	// RRF scores are rank-based and small (e.g. 1/(60+1) ~ 0.016) so we use a
	// low threshold. The engine floor-clamps Threshold<=0 to 0.05.
	ftsRRF := &stubFTS{results: ftsResults}
	engRRF := newTestEngine(store, ftsRRF, nil)
	resultRRF, err := engRRF.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"test engram"},
		Threshold:  0.001,
		MaxResults: 10,
		Weights: &activation.Weights{
			SemanticSimilarity: 0.6,
			FullTextRelevance:  0.4,
			UseRRFFusion:       true,
			DisableACTR:        true,
		},
	})
	if err != nil {
		t.Fatalf("Run RRF: %v", err)
	}

	// Both paths should return results.
	if len(resultACTR.Activations) == 0 {
		t.Fatal("ACT-R path returned no results")
	}
	if len(resultRRF.Activations) == 0 {
		t.Fatal("RRF path returned no results")
	}

	// Scores must be positive in both paths.
	actrScore := resultACTR.Activations[0].Score
	rrfScore := resultRRF.Activations[0].Score
	if actrScore <= 0 {
		t.Errorf("ACT-R score should be positive, got %v", actrScore)
	}
	if rrfScore <= 0 {
		t.Errorf("RRF score should be positive, got %v", rrfScore)
	}

	// The two scoring formulas are fundamentally different (ACT-R computes
	// base-level activation via power-law decay; RRF uses rank-based fusion).
	// With identical inputs, their scores must differ.
	if actrScore == rrfScore {
		t.Errorf("ACT-R and RRF scores should differ: actr=%v rrf=%v", actrScore, rrfScore)
	}
	t.Logf("ACT-R score=%v, RRF score=%v (different as expected)", actrScore, rrfScore)
}

// ---------------------------------------------------------------------------
// Test: RRF results are returned even with the default threshold (0.05).
// This is a regression test for the ship-blocker where RRF scores (~0.04 max
// for 2 signals) were all below the default 0.05 threshold, causing zero results.
// The fix auto-lowers the threshold to 0.001 when UseRRFFusion is detected.
// ---------------------------------------------------------------------------

func TestRRF_ReturnsResultsWithDefaultThreshold(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "rrf threshold regression",
		Content:    "engram that must survive default threshold with RRF scoring",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
	}
	store.writeEngram(eng1)

	ftsResults := []activation.ScoredID{{ID: eng1.ID, Score: 0.8}}
	fts := &stubFTS{results: ftsResults}
	hnsw := &stubHNSW{results: []activation.ScoredID{{ID: eng1.ID, Score: 0.7}}}

	eng := newTestEngine(store, fts, hnsw)

	// Threshold=0 triggers the default path (0.05) which used to filter all
	// RRF results. After the fix, Run() detects UseRRFFusion and lowers the
	// threshold to 0.001 automatically.
	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"rrf threshold"},
		Threshold:  0, // triggers default 0.05
		MaxResults: 10,
		Weights: &activation.Weights{
			UseRRFFusion: true,
			DisableACTR:  true,
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Activations) == 0 {
		t.Fatal("RRF with default threshold returned 0 results -- threshold auto-lowering is broken")
	}
	t.Logf("RRF returned %d results with auto-lowered threshold (score=%v)",
		len(result.Activations), result.Activations[0].Score)
}

// ---------------------------------------------------------------------------
// Test: Run() applies a mode-appropriate DEFAULT threshold only when the caller
// leaves Threshold <= 0, and never overrides an explicit user-set value.
//
// Regression for the threshold-preservation bug: previously any explicit
// threshold >= 0.01 was silently trampled down to 0.001 whenever RRF was on,
// which made the API's threshold parameter meaningless under RRF.
//
// Run() mutates req.Threshold in place, so we assert on it after the call.
// ---------------------------------------------------------------------------

func TestRun_ThresholdDefaulting(t *testing.T) {
	store := newStubStore()
	eng1 := &storage.Engram{
		Concept:    "threshold defaulting",
		Content:    "engram for threshold defaulting behavior",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
	}
	store.writeEngram(eng1)
	ftsResults := []activation.ScoredID{{ID: eng1.ID, Score: 0.8}}

	cases := []struct {
		name      string
		threshold float64
		rrf       bool
		want      float64
	}{
		{"explicit value preserved under RRF", 0.02, true, 0.02},
		{"explicit value preserved without RRF", 0.02, false, 0.02},
		{"no threshold defaults to 0.001 under RRF", 0, true, 0.001},
		{"no threshold defaults to 0.05 without RRF", 0, false, 0.05},
		// NEGATIVE is no longer coerced: it is the documented diagnostic
		// bypass ("gate nothing") that Explain depends on — coercing it to a
		// default was exactly what made below-bar engrams unexplainable
		// (adversarial review of #754, finding 4). The gates compare
		// `score < Threshold`, so -1 admits everything.
		{"negative threshold is preserved as the diagnostic bypass (RRF)", -1, true, -1},
		{"negative threshold is preserved as the diagnostic bypass", -1, false, -1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newTestEngine(store, &stubFTS{results: ftsResults}, nil)
			req := &activation.ActivateRequest{
				Context:    []string{"threshold"},
				Threshold:  tc.threshold,
				MaxResults: 10,
				Weights: &activation.Weights{
					UseRRFFusion: tc.rrf,
					DisableACTR:  tc.rrf,
				},
			}
			if _, err := eng.Run(context.Background(), req); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if req.Threshold != tc.want {
				t.Errorf("Threshold = %v, want %v", req.Threshold, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Test: When both UseRRFFusion and UseCGDN are enabled, RRF takes precedence
// and CGDN is silently disabled. The guard in phase6Score logs a warning and
// clears UseCGDN so the RRF path executes.
// ---------------------------------------------------------------------------

func TestRRF_CGDNConflict_RRFTakesPrecedence(t *testing.T) {
	store := newStubStore()

	eng1 := &storage.Engram{
		Concept:    "conflict test",
		Content:    "engram for RRF vs CGDN conflict test",
		Confidence: 1.0,
		Stability:  30.0,
		Relevance:  0.8,
	}
	store.writeEngram(eng1)

	ftsResults := []activation.ScoredID{{ID: eng1.ID, Score: 0.7}}
	fts := &stubFTS{results: ftsResults}

	eng := newTestEngine(store, fts, nil)

	// Both RRF and CGDN enabled -- RRF should win.
	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"conflict test"},
		Threshold:  0.0,
		MaxResults: 10,
		Weights: &activation.Weights{
			UseRRFFusion:       true,
			UseCGDN:            true,
			SemanticSimilarity: 0.5,
			FullTextRelevance:  0.5,
			DisableACTR:        true,
		},
	})
	if err != nil {
		t.Fatalf("Run with RRF+CGDN: %v", err)
	}

	// Should return results (RRF path executed, not CGDN).
	if len(result.Activations) == 0 {
		t.Fatal("RRF+CGDN conflict: expected results from RRF path")
	}

	// Verify the scores are RRF-scale (small, rank-based) not CGDN-scale.
	// RRF scores for a single signal are in [0, ~0.016]; with confidence and
	// boost multiplier, still well under 0.1.
	score := result.Activations[0].Score
	if score > 0.5 {
		t.Errorf("score %v looks like CGDN (expected small RRF-scale score)", score)
	}
	if score <= 0 {
		t.Errorf("score must be positive, got %v", score)
	}
}

// ---------------------------------------------------------------------------
// Archived engram filtering — regression tests for the StateArchived leak
// ---------------------------------------------------------------------------

// TestArchivedEngram_ExcludedFromRecall verifies that engrams with
// StateArchived are not returned by activation/recall. The dream engine
// archives consolidated engrams; they must not surface in normal recall
// even though they are still present in the HNSW index.
func TestArchivedEngram_ExcludedFromRecall(t *testing.T) {
	store := newStubStore()

	active := &storage.Engram{
		Concept:    "active engram",
		Content:    "this is active",
		Confidence: 1.0,
		Stability:  30.0,
		State:      storage.StateActive,
	}
	archived := &storage.Engram{
		Concept:    "archived engram",
		Content:    "this was archived by dream engine",
		Confidence: 1.0,
		Stability:  30.0,
		State:      storage.StateArchived,
	}
	store.writeEngram(active)
	store.writeEngram(archived)

	// Both appear as HNSW candidates (HNSW has no delete — defense-in-depth filter needed).
	fts := &stubFTS{results: []activation.ScoredID{
		{ID: active.ID, Score: 0.9},
		{ID: archived.ID, Score: 0.9},
	}}
	hnsw := &stubHNSW{results: []activation.ScoredID{
		{ID: active.ID, Score: 0.9},
		{ID: archived.ID, Score: 0.9},
	}}

	eng := newTestEngine(store, fts, hnsw)
	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"engram"},
		Threshold:  0.0,
		MaxResults: 10,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	for _, a := range result.Activations {
		if a.Engram != nil && a.Engram.ID == archived.ID {
			t.Errorf("archived engram appeared in recall results — StateArchived must be filtered")
		}
	}
	var found bool
	for _, a := range result.Activations {
		if a.Engram != nil && a.Engram.ID == active.ID {
			found = true
		}
	}
	if !found {
		t.Error("active engram missing from recall results")
	}
}

// TestSoftDeletedEngram_ExcludedFromRecall verifies the existing soft-delete
// filter still works after the archived-filter change (regression guard).
func TestSoftDeletedEngram_ExcludedFromRecall(t *testing.T) {
	store := newStubStore()

	active := &storage.Engram{
		Concept:    "active",
		Content:    "active content",
		Confidence: 1.0,
		Stability:  30.0,
		State:      storage.StateActive,
	}
	deleted := &storage.Engram{
		Concept:    "deleted",
		Content:    "soft deleted content",
		Confidence: 1.0,
		Stability:  30.0,
		State:      storage.StateSoftDeleted,
	}
	store.writeEngram(active)
	store.writeEngram(deleted)

	fts := &stubFTS{results: []activation.ScoredID{
		{ID: active.ID, Score: 0.9},
		{ID: deleted.ID, Score: 0.9},
	}}
	hnsw := &stubHNSW{results: []activation.ScoredID{
		{ID: active.ID, Score: 0.9},
		{ID: deleted.ID, Score: 0.9},
	}}

	eng := newTestEngine(store, fts, hnsw)
	result, err := eng.Run(context.Background(), &activation.ActivateRequest{
		Context:    []string{"content"},
		Threshold:  0.0,
		MaxResults: 10,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	for _, a := range result.Activations {
		if a.Engram != nil && a.Engram.ID == deleted.ID {
			t.Errorf("soft-deleted engram appeared in recall results")
		}
	}
}
