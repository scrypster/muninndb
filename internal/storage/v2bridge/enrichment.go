package v2bridge

import (
	"context"
	"errors"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/codec"
	v2 "github.com/scrypster/muninndb/internal/v2/storage"
)

const (
	embedFlag        = v2.DigestEmbed
	entityFlag       = storage.DigestEntitiesFlag
	relationFlag     = 0x10
	classifyFlag     = 0x20
	summaryFlag      = 0x40
	embedFailedFlag  = v2.DigestEmbedFailed
	enrichFailedFlag = 0x100
)

type digest struct {
	flags, failed uint16
	revs          storage.DigestStageRevs
}

func readDigest(v v2.View, k id) (digest, error) {
	var d digest
	err := v.Memories().ScanDigests((*[16]byte)(&k), func(_ *codec.HeaderV2, stages []v2.DigestStage) error {
		d = stageDigest(stages)
		return nil
	})
	return d, err
}

func stageDigest(stages []v2.DigestStage) digest {
	var d digest
	for _, row := range stages {
		flag := uint16(row.Stage)
		if row.Status == codec.DigestStatusFailed {
			switch flag {
			case embedFailedFlag:
				d.flags |= embedFailedFlag
			case storage.DigestEnrichFlag:
				d.flags |= enrichFailedFlag
			default:
				d.failed |= flag
			}
			continue
		}
		if row.Status != codec.DigestStatusApplied {
			continue
		}
		d.flags |= flag
		switch flag {
		case entityFlag:
			d.revs.Entities = row.Rev
		case relationFlag:
			d.revs.Relationships = row.Rev
		case classifyFlag:
			d.revs.Classification = row.Rev
		case summaryFlag:
			d.revs.Summary = row.Rev
		}
	}
	return d
}

func (s *Store) digest(ctx context.Context, ws [8]byte, k id) (digest, error) {
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return digest{}, emptyVaultError(err)
	}
	defer v.Close()
	return readDigest(v, k)
}

func (s *Store) GetDigestState(ctx context.Context, ws [8]byte, k id) (uint16, storage.DigestStageRevs, error) {
	d, err := s.digest(ctx, ws, k)
	return d.flags, d.revs, err
}

func (s *Store) GetDigestFlags(ctx context.Context, ws [8]byte, k id) (uint16, error) {
	d, err := s.digest(ctx, ws, k)
	return d.flags, err
}

func (s *Store) FailedStagesForEngram(ctx context.Context, ws [8]byte, e *storage.Engram) (uint16, error) {
	d, err := s.digest(ctx, ws, e.ID)
	return d.failed, err
}

func (s *Store) SetDigestFlag(ctx context.Context, ws [8]byte, k id, flags uint16) error {
	unlock := s.LockEngram(k)
	defer unlock()
	return s.SetDigestFlagLocked(ctx, ws, k, flags)
}

func (s *Store) SetDigestFlagLocked(ctx context.Context, ws [8]byte, k id, flags uint16) error {
	_, err := s.applyEnrichment(ctx, ws, k, storage.EnrichmentBundle{ExtraDigestFlags: flags}, false)
	return err
}

func (s *Store) SetDigestFlagIfLive(ctx context.Context, ws [8]byte, k id, flags uint16, hash [32]byte) error {
	unlock := s.LockEngram(k)
	defer unlock()
	_, err := s.applyEnrichment(ctx, ws, k, storage.EnrichmentBundle{RequireLive: true, ExpectedInputHash: hash, ExtraDigestFlags: flags}, false)
	return err
}

func (s *Store) MarkDigestStageFailed(ctx context.Context, ws [8]byte, k id, flags uint16, hash [32]byte, updated time.Time) error {
	_, err := s.ApplyEnrichmentAtomicWithOutcome(ctx, ws, k, storage.EnrichmentBundle{RequireLive: true, ExpectedInputHash: hash, ExpectedUpdatedAt: updated, FailedStageFlags: flags})
	return err
}

func (s *Store) ApplyEntityStage(ctx context.Context, ws [8]byte, k id, stage storage.EntityStage) error {
	unlock := s.LockEngram(k)
	defer unlock()
	return s.ApplyEntityStageLocked(ctx, ws, k, stage)
}

func (s *Store) ApplyEntityStageLocked(ctx context.Context, ws [8]byte, k id, stage storage.EntityStage) error {
	_, err := s.ApplyEnrichmentAtomicLocked(ctx, ws, k, storage.EnrichmentBundle{ApplyEntities: true, Entities: stage.Records, Source: stage.Source, Explicit: stage.Explicit})
	return err
}

func (s *Store) UpdateDigest(ctx context.Context, ws [8]byte, k id, summary string, points []string, mt, label string) error {
	unlock := s.LockEngram(k)
	defer unlock()
	return s.UpdateDigestLocked(ctx, ws, k, summary, points, mt, label)
}

func (s *Store) UpdateDigestLocked(ctx context.Context, ws [8]byte, k id, summary string, points []string, mt, label string) error {
	_, err := s.ApplyEnrichmentAtomicLocked(ctx, ws, k, storage.EnrichmentBundle{Explicit: true, ApplyDigest: true, Summary: summary, KeyPoints: points, MemoryType: mt, TypeLabel: label})
	return err
}

func (s *Store) ApplyEnrichmentAtomicWithOutcome(ctx context.Context, ws [8]byte, k id, b storage.EnrichmentBundle) (storage.EnrichmentApplyOutcome, error) {
	unlock := s.LockEngram(k)
	defer unlock()
	return s.ApplyEnrichmentAtomicLocked(ctx, ws, k, b)
}

func (s *Store) ApplyEnrichmentAtomicLocked(ctx context.Context, ws [8]byte, k id, b storage.EnrichmentBundle) (storage.EnrichmentApplyOutcome, error) {
	return s.applyEnrichment(ctx, ws, k, b, true)
}

func (s *Store) applyEnrichment(ctx context.Context, ws [8]byte, k id, b storage.EnrichmentBundle, outcome bool) (storage.EnrichmentApplyOutcome, error) {
	var out storage.EnrichmentApplyOutcome
	v, err := s.Pin(ctx, ws)
	if err != nil {
		return out, err
	}
	defer v.Close()
	var h *codec.HeaderV2
	var ok bool
	var body string
	if b.RequireLive && b.ExpectedInputHash != [32]byte{} {
		h, body, ok, err = v.Memories().Get(k)
	} else {
		h, ok, err = v.Memories().GetHeader(k)
	}
	if err != nil {
		return out, err
	}
	if !ok {
		if b.RequireLive {
			return out, storage.ErrSupersededDeleted
		}
		return out, storage.ErrNotFound
	}
	if b.RequireLive {
		e := record(h, body)
		if !storage.EnrichmentTargetLive(e, s.now()) || b.ExpectedInputHash != [32]byte{} && storage.EnrichmentInputHash(e) != b.ExpectedInputHash {
			return out, storage.ErrSupersededDeleted
		}
	}
	if !b.ExpectedUpdatedAt.IsZero() && b.ExpectedUpdatedAt.UnixNano() != h.UpdatedAtNs {
		return out, storage.ErrEnrichmentConflict
	}
	var d digest
	if !b.Explicit && (b.ApplyEntities || b.ApplyRelations || b.ApplyClassify || b.ApplySummary || b.ApplyDigest) {
		d, err = readDigest(v, k)
		if err != nil {
			return out, err
		}
	}
	var commands []v2.Prepared
	applied := b.ExtraDigestFlags &^ (embedFailedFlag | enrichFailedFlag)
	failed := b.FailedStageFlags | b.ExtraDigestFlags&embedFailedFlag
	if b.ExtraDigestFlags&enrichFailedFlag != 0 || b.FailedStageFlags&storage.AllEnrichmentStageFlags == storage.AllEnrichmentStageFlags {
		failed |= storage.DigestEnrichFlag
	}
	guard, err := v2.PrepareDigestUpdate(v2.DigestUpdate{ID: k, InputRev: h.InputRev, RecordRev: h.RecordRev, Applied: applied, Failed: failed, Live: b.RequireLive})
	if err != nil {
		return out, err
	}
	commands = append(commands, guard)
	for _, flag := range []uint8{entityFlag, relationFlag, classifyFlag, summaryFlag} {
		if !b.Explicit && d.flags&uint16(flag) != 0 {
			continue
		}
		in := v2.EnrichmentInput{ID: k, Stage: flag, ExpectedInputRev: &h.InputRev}
		if len(commands) == 1 {
			in.ExpectedUpdatedAtNs = nanos(b.ExpectedUpdatedAt)
		}
		switch flag {
		case entityFlag:
			if !b.ApplyEntities {
				continue
			}
			for _, r := range b.Entities {
				in.Entities = append(in.Entities, v2.InlineEntityInput{Name: r.Name, Source: b.Source, Explicit: b.Explicit, EntityType: r.Type, Confidence: r.Confidence})
			}
		case relationFlag:
			if !b.ApplyRelations || !b.Explicit && (d.flags|out.AppliedStages)&entityFlag == 0 {
				continue
			}
			names, err := v.Entities().ListMentions(k)
			if err != nil {
				return out, err
			}
			accepted := make(map[[8]byte]string, len(names)+len(b.Entities))
			for _, name := range names {
				accepted[keys.EntityNameHash(name)] = name
			}
			if out.AppliedStages&entityFlag != 0 {
				for _, entity := range b.Entities {
					accepted[keys.EntityNameHash(entity.Name)] = entity.Name
				}
			}
			for _, r := range b.Relationships {
				r.FromEntity = accepted[keys.EntityNameHash(r.FromEntity)]
				r.ToEntity = accepted[keys.EntityNameHash(r.ToEntity)]
				if r.FromEntity == "" || r.ToEntity == "" {
					out.SkippedRelationships++
					continue
				}
				if r.Source == "" {
					r.Source = b.Source
				}
				in.Relationships = append(in.Relationships, relationship(r))
			}
			out.AppliedRelationships = len(in.Relationships)
			if len(b.Relationships) > 0 && out.AppliedRelationships == 0 {
				continue
			}
		case classifyFlag:
			if !b.ApplyClassify && !(b.ApplyDigest && (b.MemoryType != "" || b.TypeLabel != "")) {
				continue
			}
			if !b.Explicit && (storage.MemoryType(h.MemoryType) != storage.TypeFact || h.TypeLabel != "") {
				continue
			}
			if mt, ok := storage.ParseMemoryType(b.MemoryType); b.MemoryType != "" && ok {
				value := codec.MemoryType(mt)
				in.MemoryType = &value
			}
			if b.TypeLabel != "" {
				in.TypeLabel = &b.TypeLabel
			}
		case summaryFlag:
			if !b.ApplySummary && !(b.ApplyDigest && (b.Summary != "" || len(b.KeyPoints) > 0)) {
				continue
			}
			if !b.Explicit && (h.Summary != "" || len(h.KeyPoints) > 0) {
				continue
			}
			if b.Summary != "" {
				in.Summary = &b.Summary
			}
			in.KeyPoints = b.KeyPoints
			in.HasKeyPoints = len(b.KeyPoints) > 0
		}
		p, err := v2.PrepareApplyEnrichment(in)
		if err != nil {
			return out, err
		}
		commands = append(commands, p)
		out.AppliedStages |= uint16(flag)
	}
	if len(commands) == 1 && (applied&storage.AllEnrichmentStageFlags != 0 || b.Explicit && b.ApplyRelations) {
		stamp := max(h.UpdatedAtNs+1, s.clock.NowUnixNano())
		touch, err := v2.PrepareUpdateMeta(v2.MetaUpdate{ID: k, UpdatedAtNs: &stamp})
		if err != nil {
			return out, err
		}
		commands = append(commands, touch)
	}
	cmd := guard
	if len(commands) > 1 {
		cmd, err = v2.PrepareBatch(commands...)
		if err != nil {
			return out, err
		}
	}
	commit, err := s.SubmitPinned(ctx, v.Stamp(), cmd)
	if errors.Is(err, v2.ErrTargetNotLive) {
		return out, storage.ErrSupersededDeleted
	}
	if errors.Is(err, v2.ErrConflict) {
		return out, storage.ErrEnrichmentConflict
	}
	if err != nil {
		return out, err
	}
	if !outcome {
		return out, nil
	}
	results, _ := commit.Result.([]any)
	for _, result := range results {
		if stage, ok := result.(v2.ApplyEnrichmentResult); ok && !stage.Applied {
			return storage.EnrichmentApplyOutcome{}, storage.ErrSupersededDeleted
		}
	}
	out.AppliedStages |= applied & storage.AllEnrichmentStageFlags
	out.DigestFlags, out.StageRevs, err = s.GetDigestState(ctx, ws, k)
	if err != nil {
		return out, err
	}
	e, err := s.GetEngramUncached(ctx, ws, k)
	if err == nil {
		out.UpdatedAt = e.UpdatedAt
	}
	return out, err
}
