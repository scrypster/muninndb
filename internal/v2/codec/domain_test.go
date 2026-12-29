package codec_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func checkRecord[T any](t *testing.T, key []byte, want T, encode func(T) ([]byte, error), decode func([]byte) (T, error), replicated bool) {
	t.Helper()
	raw, err := encode(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decode(raw)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%T round trip got %+v, %v", want, got, err)
	}
	if err := codec.ValidateKeyAndEnvelope(key, raw); err != nil {
		t.Fatal(err)
	}
	for _, validate := range []func([]byte, []byte) error{codec.ValidateSnapshotKeyAndEnvelope, codec.ValidateReplicatedKeyAndEnvelope} {
		if err := validate(key, raw); (err == nil) != replicated {
			t.Fatalf("%T inclusion %v", want, err)
		}
	}
	if codec.ValidateKeyAndEnvelope(append(bytes.Clone(key), 0), raw) == nil {
		t.Fatalf("%T accepted invalid key", want)
	}
	raw[len(raw)-1] ^= 1
	if codec.ValidateKeyAndEnvelope(key, raw) == nil {
		t.Fatalf("%T accepted corruption", want)
	}
}

func TestDomainRecords(t *testing.T) {
	s := prefix.Scope{DatasetID: prefix.ID16{1}, VaultID: prefix.ID16{2}, IncarnationID: prefix.ID16{3}}
	a, b, h, cred := [16]byte{4}, [16]byte{5}, [32]byte{6}, [8]byte{7}
	at := time.Unix(1000, 0).UTC()
	mode := "balanced"
	checkRecord(t, prefix.GlobalAdminUserKey(s.DatasetID, "operator"), codec.AdminUser{Username: "operator", PassHash: []byte("digest"), Salt: []byte{2}, Role: "owner"}, codec.EncodeAdminUser, codec.DecodeAdminUser, true)
	checkRecord(t, prefix.GlobalAPIKeyKey(s.DatasetID, h), codec.APIKey{ID: "a", KeyHash: h, Vault: "example", Mode: "append"}, codec.EncodeAPIKey, codec.DecodeAPIKey, true)
	checkRecord(t, prefix.GlobalCapabilityKey(s.DatasetID, h), codec.Capability{ID: "a", KeyHash: h, Vault: "example", Mode: "observe", Origin: "workflow", ExpiresAt: &at}, codec.EncodeCapability, codec.DecodeCapability, true)
	checkRecord(t, prefix.GlobalAPIKeyVaultIdxKey(s.DatasetID, s.VaultID, "a"), codec.CredentialIndex{ID: "a", VaultID: s.VaultID, KeyHash: h}, codec.EncodeAPIKeyVaultIdx, codec.DecodeAPIKeyVaultIdx, true)
	checkRecord(t, prefix.GlobalCapabilityVaultIdxKey(s.DatasetID, s.VaultID, "a"), codec.CredentialIndex{ID: "a", VaultID: s.VaultID, KeyHash: h}, codec.EncodeCapabilityVaultIdx, codec.DecodeCapabilityVaultIdx, true)
	checkRecord(t, prefix.GlobalVaultConfigKey(s.DatasetID, s.VaultID), codec.VaultConfig{VaultID: s.VaultID, Name: "example", Public: true, Plasticity: &codec.PlasticityConfig{Preset: "working", RecallMode: &mode}}, codec.EncodeVaultConfig, codec.DecodeVaultConfig, true)
	checkRecord(t, prefix.BulkStagingJobKey(s.DatasetID, s.VaultID, a), codec.BulkStagingJob{VaultID: s.VaultID, JobID: a, Cursor: []byte{2}}, codec.EncodeBulkStagingJob, codec.DecodeBulkStagingJob, true)
	checkRecord(t, prefix.ProviderHealthKey(h), codec.ProviderHealth{BackendID: h, State: 2, Reason: "throttle", RateLimitUntil: at, ProviderRetryUntil: at, Generation: 3}, codec.EncodeProviderHealth, codec.DecodeProviderHealth, false)
	checkRecord(t, prefix.ContradictionKey(s, a, b), codec.Contradiction{A: a, B: b, ConceptHash: 5, RelType: codec.RelContradicts}, codec.EncodeContradiction, codec.DecodeContradiction, true)
	checkRecord(t, prefix.PASTransitionKey(s, a, b), codec.PASTransition{Src: a, Dst: b, Count: 8}, codec.EncodePASTransition, codec.DecodePASTransition, true)
	checkRecord(t, prefix.OrdinalKey(s, a, b), codec.Ordinal{ParentID: a, ChildID: b, Ordinal: 3}, codec.EncodeOrdinal, codec.DecodeOrdinal, true)
	checkRecord(t, prefix.EpisodeKey(s, a), codec.Episode{ID: a, Title: "group", CreatedAt: at}, codec.EncodeEpisode, codec.DecodeEpisode, true)
	checkRecord(t, prefix.EpisodeFrameKey(s, a, 3), codec.EpisodeFrame{EpisodeID: a, EngramID: b, Position: 3, Note: "step"}, codec.EncodeEpisodeFrame, codec.DecodeEpisodeFrame, true)
	checkRecord(t, prefix.CoherenceKey(s), codec.Coherence{Counters: [7]int64{2, 4, 6}}, codec.EncodeCoherence, codec.DecodeCoherence, true)
	checkRecord(t, prefix.VaultWeightsKey(s), codec.VaultWeights{Weights: [6]float64{.5, .5}, LearningRate: .01, UpdateCount: 5}, codec.EncodeVaultWeights, codec.DecodeVaultWeights, true)
	checkRecord(t, prefix.DreamStateKey(s), codec.DreamState{LastDreamAtNs: 3, EngramsAtDream: 5}, codec.EncodeDreamState, codec.DecodeDreamState, true)
	checkRecord(t, prefix.RecallEventKey(s, a), codec.RecallEvent{ID: a, Context: []string{"search"}, Entries: []codec.RecallSurfacedEntry{{ID: "item", Score: .7}}}, codec.EncodeRecallEvent, codec.DecodeRecallEvent, true)
	checkRecord(t, prefix.RecallReadOnlyHeaderKey(s, a), codec.RecallReadOnlyHeader{EventID: a, At: 8, Unverified: 1}, codec.EncodeRecallReadOnlyHeader, codec.DecodeRecallReadOnlyHeader, true)
	checkRecord(t, prefix.RecallLabelKey(s, a, b, cred), codec.RecallLabel{EventID: a, EngramID: b, CredHash: cred, Polarity: 1}, codec.EncodeRecallLabel, codec.DecodeRecallLabel, true)
	checkRecord(t, prefix.RecallDayMarkerKey(s, a, b, cred), codec.RecallDayMarker{DayID: a, EngramID: b, CredHash: cred, Posts: 2}, codec.EncodeRecallDayMarker, codec.DecodeRecallDayMarker, true)
	checkRecord(t, prefix.ProspectiveIntentKey(s, "meeting", a), codec.ProspectiveIntent{ID: a, Cue: "meeting", OneShot: true, Cues: []string{"meeting"}}, codec.EncodeProspectiveIntent, codec.DecodeProspectiveIntent, true)
	checkRecord(t, prefix.PendingEffectBundleKey(s, a), codec.PendingEffectBundle{ID: a, Effects: []byte{1, 2}}, codec.EncodePendingEffectBundle, codec.DecodePendingEffectBundle, true)
	checkRecord(t, prefix.HNSWManifestKey(s, h), codec.HNSWManifest{SpaceID: h, Generation: 4, Chunks: 2, Count: 2, Dim: 16, Sequence: 31}, codec.EncodeHNSWManifest, codec.DecodeHNSWManifest, false)
	checkRecord(t, prefix.HNSWGraphChunkKey(s, h, 4, 0), []byte{1, 2, 3}, codec.EncodeHNSWGraphChunk, codec.DecodeHNSWGraphChunk, false)
	checkRecord(t, prefix.ArchiveAssocKey(s, a, 1, b), codec.AssocEdge{RelType: codec.RelSupports, Weight: .5}, codec.EncodeAssocEdge, codec.DecodeAssocEdge, true)
	checkRecord(t, prefix.WorkJobKey(s, a, 1, h, 2), codec.WorkJob{Stage: 1, EngramID: a, SpaceID: h, InputRev: 2, DueAtNs: 7}, codec.EncodeWorkJob, codec.DecodeWorkJob, true)
	due := prefix.WorkDueIdxKey(s, 7, 1, h, a, 2)
	if err := codec.ValidateReplicatedKeyAndEnvelope(due, codec.EncodeMarker()); err != nil {
		t.Fatal(err)
	}
}

func TestDomainRowLimitsAndIdentity(t *testing.T) {
	s := prefix.Scope{}
	id := [16]byte{1}
	if _, err := codec.EncodeEpisode(codec.Episode{ID: id, Title: strings.Repeat("a", codec.MaxSingleRowBytes)}); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatal(err)
	}
	if _, err := codec.EncodeHNSWGraphChunk(make([]byte, codec.MaxHNSWChunkBytes+1)); !errors.Is(err, codec.ErrPayloadTooLarge) {
		t.Fatal(err)
	}
	raw, err := codec.EncodeHNSWGraphChunk(make([]byte, codec.MaxHNSWChunkBytes))
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.ValidateKeyAndEnvelope(prefix.HNSWGraphChunkKey(s, prefix.Hash32{1}, 1, 0), raw); err != nil {
		t.Fatal(err)
	}
	raw, err = codec.EncodeEpisode(codec.Episode{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(prefix.EpisodeKey(s, prefix.ID16{2}), raw); !errors.Is(err, codec.ErrMalformedPayload) {
		t.Fatal(err)
	}
	if _, err := codec.EncodeCapability(codec.Capability{ID: "id", Vault: "example", KeyHash: [32]byte{1}, Mode: "full"}); err == nil {
		t.Fatal("capability without expiry")
	}
	if _, err := codec.EncodeAPIKey(codec.APIKey{ID: "id", Vault: "example", KeyHash: [32]byte{1}, Mode: "admin"}); err == nil {
		t.Fatal("admin credential")
	}
}

func TestReadImportedDomain(t *testing.T) {
	key := prefix.GlobalAdminUserKey(prefix.ID16{1}, "operator")
	data, err := json.Marshal(map[string]any{"username": "operator", "pass_hash": []byte("digest")})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := codec.EncodeImportedFields(key, data)
	if err != nil {
		t.Fatal(err)
	}
	if err := codec.ValidateReplicatedKeyAndEnvelope(key, raw); err != nil {
		t.Fatal(err)
	}
	got, err := codec.DecodeDomainRow(key, raw, codec.DecodeAdminUser)
	if err != nil || got.Username != "operator" || string(got.PassHash) != "digest" {
		t.Fatal(got, err)
	}
}

func TestImportedDomainValidation(t *testing.T) {
	s := prefix.Scope{DatasetID: [16]byte{1}}
	a, b := [16]byte{1}, [16]byte{2}
	for _, tc := range []struct {
		key   []byte
		value any
	}{
		{prefix.EpisodeKey(s, a), codec.Episode{ID: b}},
		{prefix.EpisodeFrameKey(s, a, 1), codec.EpisodeFrame{EpisodeID: b, Position: 1, EngramID: a}},
		{prefix.EpisodeFrameKey(s, a, 1), codec.EpisodeFrame{EpisodeID: a, Position: 2, EngramID: b}},
	} {
		data, err := json.Marshal(tc.value)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := codec.EncodeImportedFields(tc.key, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := codec.ValidateSnapshotKeyAndEnvelope(tc.key, raw); !errors.Is(err, codec.ErrMalformedPayload) {
			t.Errorf("mismatched %v: %v", tc.value, err)
		}
	}
	for _, key := range [][]byte{prefix.ProviderHealthKey([32]byte{1}), prefix.GlobalAPIKeyKey(s.DatasetID, [32]byte{1})} {
		raw, err := codec.EncodeImportedFields(key, []byte("NOT-VALID-JSON!!!"))
		if err != nil {
			t.Fatal(err)
		}
		if err := codec.ValidateKeyAndEnvelope(key, raw); !errors.Is(err, codec.ErrMalformedPayload) {
			t.Errorf("invalid imported %x: %v", key, err)
		}
		if key[0] == prefix.DatasetGlobal {
			if err := codec.ValidateReplicatedKeyAndEnvelope(key, raw); !errors.Is(err, codec.ErrMalformedPayload) {
				t.Errorf("invalid replicated API key: %v", err)
			}
		}
	}
}
