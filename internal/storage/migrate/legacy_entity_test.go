package migrate

import (
	"testing"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func legacyEntityKey(name string) []byte {
	h := keys.EntityNameHash(name)
	k := make([]byte, 9)
	k[0] = prefix.Entity
	copy(k[1:], h[:])
	return k
}

func TestV6_DiscriminatorRejectsRelocatedKey(t *testing.T) {
	rec := legacyEntityRecord{Name: "Cindersmith", MentionCount: 1}
	val, err := msgpack.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	scoped := keys.EntityKey([8]byte{1}, keys.EntityNameHash(rec.Name))
	if IsLegacyEntityRecord(scoped, val) {
		t.Error("discriminator accepted a vault-scoped (17-byte) key as legacy")
	}
	if !IsLegacyEntityRecord(legacyEntityKey(rec.Name), val) {
		t.Error("discriminator rejected a genuine legacy record")
	}
}

func TestV6DiscriminatorMatchesLiveEncoder(t *testing.T) {
	live := storage.EntityRecord{
		Name: "Cindersmith", Type: "system", Confidence: 0.75, Source: "inline",
		UpdatedAt: 12, FirstSeen: 11, MentionCount: 5, State: "active",
	}
	val, err := msgpack.Marshal(live)
	if err != nil {
		t.Fatalf("marshal live record: %v", err)
	}
	if !IsLegacyEntityRecord(legacyEntityKey(live.Name), val) {
		t.Fatal("the discriminator does not recognise a record written by the live encoder")
	}

	var frozen legacyEntityRecord
	if err := msgpack.Unmarshal(val, &frozen); err != nil {
		t.Fatalf("frozen copy cannot decode the live shape: %v", err)
	}
	if frozen.Name != live.Name || frozen.Type != live.Type || frozen.Source != live.Source ||
		frozen.State != live.State || frozen.MergedInto != live.MergedInto ||
		frozen.Confidence != live.Confidence || frozen.MentionCount != live.MentionCount ||
		frozen.FirstSeen != live.FirstSeen || frozen.UpdatedAt != live.UpdatedAt {
		t.Errorf("frozen copy drifted from the live struct: %+v vs %+v", frozen, live)
	}
}
