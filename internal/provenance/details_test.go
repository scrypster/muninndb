package provenance

import (
	"encoding/json"
	"testing"
	"time"
)

// TestProvenance_NewEntryIsOldBinaryReadable pins the other compat direction:
// a Details-carrying entry must still decode into the pre-Details struct shape
// (an older binary ignores the unknown key rather than failing the read).
func TestProvenance_NewEntryIsOldBinaryReadable(t *testing.T) {
	effective := time.Now()
	blob, err := json.Marshal(ProvenanceEntry{
		Timestamp: time.Now(),
		Source:    SourceHuman,
		AgentID:   "user:test",
		Operation: "evolve",
		Details:   &Details{PredecessorID: "01ABC", Reason: "why", EffectiveAt: &effective},
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	// The pre-Details struct, as an old binary would define it.
	var old struct {
		Timestamp time.Time
		Source    SourceType
		AgentID   string
		Operation string
		Note      string
	}
	if err := json.Unmarshal(blob, &old); err != nil {
		t.Fatalf("a new entry must decode on an old binary, got: %v", err)
	}
	if old.Operation != "evolve" || old.AgentID != "user:test" {
		t.Errorf("old-shape decode lost fields: %+v", old)
	}
}

// TestProvenance_DetailsOmittedWhenUnset pins that entries with no details add
// no bytes and no empty object to the stored record.
func TestProvenance_DetailsOmittedWhenUnset(t *testing.T) {
	blob, err := json.Marshal(ProvenanceEntry{
		Timestamp: time.Now(),
		Source:    SourceInferred,
		Operation: "update-relevance",
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(blob, &raw); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if _, ok := raw["Details"]; ok {
		t.Errorf("Details key present on an entry that has none: %s", blob)
	}
}
