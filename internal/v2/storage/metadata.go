package storage

import (
	"math"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type accessUpdate struct {
	id    [16]byte
	at    int64
	delta uint32
}

type PreparedTouchAccess = mutation[accessUpdate]

func PrepareTouchAccess(id [16]byte, atNs int64, delta uint32) (*PreparedTouchAccess, error) {
	if id == [16]byte{} || delta == 0 {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdDomain, accessUpdate{id, atNs, delta}, 0, func(w *cmdScratch, s prefix.Scope, _ int64, u accessUpdate) (any, error) {
		h, ok, err := readHeaderScratch(w, s, u.id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrNotFound
		}
		h.AccessCount += min(u.delta, math.MaxUint32-h.AccessCount)
		if !h.HasLastAccess() || u.at > h.LastAccessNs {
			if h.HasLastAccess() {
				w.Delete(prefix.LastAccessIdxKey(s, h.LastAccessNs, h.ID))
			}
			h.SetLastAccess(u.at)
			w.Set(prefix.LastAccessIdxKey(s, u.at, h.ID), codec.EncodeMarker())
		}
		h.RecordRev++
		if err := writeHeaderScratch(w, s, h); err != nil {
			return nil, err
		}
		return h.RecordRev, appendProvenance(w, s, h.ID, codec.ProvenanceRecord{Event: "update-meta", RecordedAtNs: u.at, LineageID: h.LineageID})
	}), nil
}

type MetaUpdate struct {
	ID                               [16]byte
	Confidence, Relevance, Stability *float32
	Trust                            *codec.TrustLevel
	State                            *codec.LifecycleState
	AccessCount                      *uint32
	LastAccessNs, UpdatedAtNs        *int64
}

type PreparedUpdateMeta = mutation[MetaUpdate]

func copyOptional[T any](v *T) *T {
	if v == nil {
		return nil
	}
	val := *v
	return &val
}

func unitScore(x float32) bool { return x >= 0 && x <= 1 }
func PrepareUpdateMeta(u MetaUpdate) (*PreparedUpdateMeta, error) {
	if u.ID == [16]byte{} || u == (MetaUpdate{ID: u.ID}) {
		return nil, ErrInvalidRequest
	}
	if u.State != nil && *u.State > codec.StateArchived && *u.State != codec.StateSoftDeleted ||
		u.Trust != nil && *u.Trust > codec.TrustUntrusted ||
		u.Confidence != nil && !unitScore(*u.Confidence) || u.Relevance != nil && !unitScore(*u.Relevance) ||
		u.Stability != nil && !(*u.Stability >= 0 && *u.Stability <= math.MaxFloat32) {
		return nil, ErrInvalidRequest
	}
	u.State = copyOptional(u.State)
	u.Trust = copyOptional(u.Trust)
	u.Confidence = copyOptional(u.Confidence)
	u.Relevance = copyOptional(u.Relevance)
	u.Stability = copyOptional(u.Stability)
	u.AccessCount = copyOptional(u.AccessCount)
	u.LastAccessNs = copyOptional(u.LastAccessNs)
	u.UpdatedAtNs = copyOptional(u.UpdatedAtNs)
	return newMutation(cmdDomain, u, 36, updateMeta), nil
}

func updateMeta(w *cmdScratch, s prefix.Scope, now int64, u MetaUpdate) (any, error) {
	h, ok, err := readHeaderScratch(w, s, u.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotFound
	}
	if u.AccessCount != nil {
		h.AccessCount = *u.AccessCount
	}
	if u.LastAccessNs != nil {
		if h.HasLastAccess() {
			w.Delete(prefix.LastAccessIdxKey(s, h.LastAccessNs, h.ID))
		}
		h.SetLastAccess(*u.LastAccessNs)
		w.Set(prefix.LastAccessIdxKey(s, h.LastAccessNs, h.ID), codec.EncodeMarker())
	}
	if u.Confidence != nil {
		h.Confidence = *u.Confidence
	}
	if u.Stability != nil {
		h.Stability = *u.Stability
	}
	if u.Trust != nil {
		h.Trust = *u.Trust
	}
	if u.Relevance != nil {
		w.Delete(relevanceKey(s, h))
		h.Relevance = *u.Relevance
		w.Set(relevanceKey(s, h), codec.EncodeMarker())
	}
	if u.UpdatedAtNs != nil {
		h.SetUpdatedAt(*u.UpdatedAtNs)
	} else {
		h.SetUpdatedAt(now)
	}
	if u.State != nil && *u.State != h.State {
		if h.State == codec.StateSoftDeleted {
			return nil, ErrRestoreRequired
		}
		if *u.State == codec.StateSoftDeleted {
			result, err := softDeleteHeader(w, s, h, now)
			return result.RecordRev, err
		}
		old := h.State
		wasEligible := eligibleForFTS(h)
		h.State = *u.State
		if err := reconcileFTSScratch(w, s, h, wasEligible); err != nil {
			return nil, err
		}
		if h.State.IsRetired() {
			if err := retireWorkJobsForEngramScratch(w, s, u.ID, now, true); err != nil {
				return nil, err
			}
		}
		w.Delete(prefix.StateIdxKey(s, byte(old), u.ID))
		w.Set(prefix.StateIdxKey(s, byte(h.State), u.ID), codec.EncodeMarker())
		if old.IsRetired() != h.State.IsRetired() {
			stats, err := readVaultStatsScratch(w, s)
			if err != nil {
				return nil, err
			}
			if h.State.IsRetired() {
				stats.Retired++
			} else if stats.Retired > 0 {
				stats.Retired--
			}
			if err := writeVaultStatsScratch(w, s, stats); err != nil {
				return nil, err
			}
			if err := setRetiredBitScratch(w, s, h.DenseOrdinal, h.State.IsRetired()); err != nil {
				return nil, err
			}
		}
		if err := syncLineagePathHeaderScratch(w, s, h); err != nil {
			return nil, err
		}
	}
	h.RecordRev++
	return h.RecordRev, writeHeaderScratch(w, s, h)
}

type PreparedUpsertEntity = mutation[InlineEntityInput]

func PrepareUpsertEntity(in InlineEntityInput) (*PreparedUpsertEntity, error) {
	normalized := normalizeEntities([]InlineEntityInput{in})
	if len(normalized) != 1 || !unitScore(in.Confidence) {
		return nil, ErrInvalidRequest
	}
	e := normalized[0]
	return newMutation(cmdDomain, e, e.stringBytes(), upsertEntity), nil
}

func upsertEntity(w *cmdScratch, s prefix.Scope, now int64, e InlineEntityInput) (any, error) {
	key := prefix.EntityKey(s, e.Name)
	rec, ok, err := scratchRow(w, key, codec.DecodeEntityRecord)
	if err != nil {
		return nil, err
	}
	if !ok {
		rec.Name = e.Name
		rec.FirstSeenNs = now
	}
	if e.State != "" {
		switch e.State {
		case "active", "deprecated", "merged", "resolved":
		default:
			return nil, ErrInvalidRequest
		}
		rec.State = e.State
		if rec.State != "merged" {
			rec.MergedInto = ""
		}
	}
	if e.MergedInto != "" {
		if rec.State != "merged" {
			return nil, ErrInvalidRequest
		}
		rec.MergedInto = e.MergedInto
	}
	if e.displayName != "" {
		rec.DisplayName = e.displayName
	}
	if e.EntityType != "" {
		rec.EntityType = e.EntityType
	}
	if e.Source != "" {
		rec.Source = e.Source
	}
	rec.Confidence = max(rec.Confidence, e.Confidence)
	rec.LastSeenNs = now
	raw, err := codec.EncodeEntityRecord(rec)
	if err != nil {
		return nil, err
	}
	w.Set(key, raw)
	return nil, nil
}

type entityLink struct {
	id     [16]byte
	entity InlineEntityInput
}

type PreparedLinkEntity = mutation[entityLink]

func PrepareEntityReference(id [16]byte, name string) (*PreparedLinkEntity, error) {
	return PrepareLinkEntity(id, InlineEntityInput{Name: name, referenceOnly: true})
}

func PrepareLinkEntity(id [16]byte, in InlineEntityInput) (*PreparedLinkEntity, error) {
	normalized := normalizeEntities([]InlineEntityInput{in})
	if id == [16]byte{} || len(normalized) != 1 || !unitScore(in.Confidence) {
		return nil, ErrInvalidRequest
	}
	e := normalized[0]
	return newMutation(cmdDomain, entityLink{id, e}, e.stringBytes(), func(w *cmdScratch, s prefix.Scope, now int64, l entityLink) (any, error) {
		h, ok, err := readHeaderScratch(w, s, l.id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrNotFound
		}
		return nil, addEntitiesScratch(w, s, l.id, h.CreatedAtNs, now, []InlineEntityInput{l.entity})
	}), nil
}

type relationship struct {
	entities []InlineEntityInput
	id       [16]byte
	rel      InlineRelationshipInput
}

type PreparedUpsertRelationship = mutation[relationship]

func PrepareUpsertRelationship(id [16]byte, in InlineRelationshipInput) (*PreparedUpsertRelationship, error) {
	normalized := normalizeRelationships([]InlineRelationshipInput{in})
	if id == [16]byte{} || len(normalized) != 1 || !unitScore(in.Confidence) {
		return nil, ErrInvalidRequest
	}
	r := normalized[0]
	return newMutation(cmdDomain, relationship{id: id, rel: r, entities: normalizeEntities([]InlineEntityInput{{Name: in.From}, {Name: in.To}})}, len(in.From)+len(in.To)+len(r.From)+len(r.To)+len(r.Predicate)+len(r.Source), func(w *cmdScratch, s prefix.Scope, now int64, l relationship) (any, error) {
		h, ok, err := readHeaderScratch(w, s, l.id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrNotFound
		}
		if err := addEntitiesScratch(w, s, l.id, h.CreatedAtNs, now, l.entities); err != nil {
			return nil, err
		}
		return nil, addRelationshipsScratch(w, s, l.id, now, []InlineRelationshipInput{l.rel})
	}), nil
}
