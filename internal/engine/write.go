package engine

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/scrypster/muninndb/internal/cognitive"
	"github.com/scrypster/muninndb/internal/engine/autoassoc"
	"github.com/scrypster/muninndb/internal/metrics"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

type preparedWrite struct {
	ws             [8]byte
	vault          string
	eng            *storage.Engram
	mode           string
	entities       []mbp.InlineEntity
	relationships  []mbp.InlineEntityRelationship
	skipEnrichment bool
}

type contentKey struct {
	ws   [8]byte
	hash [32]byte
}

func (e *Engine) replayOperation(ctx context.Context, id string) (*mbp.WriteResponse, error) {
	receipt, err := e.store.CheckIdempotency(ctx, id)
	if err != nil || receipt == nil {
		return nil, err
	}
	return &mbp.WriteResponse{ID: receipt.EngramID, Hint: "idempotent"}, nil
}

func (e *Engine) recordOperation(ctx context.Context, opID, engramID string) {
	if err := e.store.WriteIdempotency(ctx, opID, engramID); err != nil {
		slog.Warn("engine: failed to store idempotency receipt", "op_id", opID, "id", engramID, "err", err)
	}
}

func dedupMode(upsert bool) storage.DedupMode {
	if upsert {
		return storage.DedupIndependent
	}
	return storage.DedupByContent
}

func (e *Engine) callerVector(vector []float32) bool {
	_, native := e.store.(nativeSpaces)
	return len(vector) > 0 && (native || e.semantic != nil)
}

func (e *Engine) prepareWrite(ctx context.Context, ws [8]byte, req *mbp.WriteRequest, now time.Time) (preparedWrite, error) {
	trust, err := resolveTrust(ctx, req.Trust)
	if err != nil {
		return preparedWrite{}, err
	}
	eng := &storage.Engram{
		DedupMode:  dedupMode(req.UpsertMode),
		Concept:    req.Concept,
		Content:    req.Content,
		Tags:       slices.Clone(req.Tags),
		Confidence: confidenceFromRequest(req.Confidence),
		Stability:  req.Stability,
		Importance: importanceFromRequest(req.Importance),
		MemoryType: storage.MemoryType(req.MemoryType),
		TypeLabel:  req.TypeLabel,
		Trust:      trust,
	}
	if req.CreatedAt != nil {
		if err := validateCreatedAt(*req.CreatedAt); err != nil {
			return preparedWrite{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
		eng.CreatedAt = *req.CreatedAt
	}
	if err := applyValidity(eng, req.ValidFrom, req.ValidUntil); err != nil {
		return preparedWrite{}, err
	}

	vault := req.Vault
	if vault == "" {
		vault = "default"
	}
	mode := e.ResolveVaultPlasticity(vault).InlineEnrichment
	p := preparedWrite{ws: ws, vault: vault, eng: eng, mode: mode}
	var links []mbp.InlineRelationship
	if mode != "background_only" {
		eng.Summary = req.Summary
		p.entities = req.Entities
		p.relationships = req.EntityRelationships
		links = req.Relationships
	} else if !req.UpsertMode {
		for _, link := range req.Relationships {
			if link.Relation == storage.RelSupersedes.Name() {
				return preparedWrite{}, fmt.Errorf("%w: write refused, nothing was stored: vault %q has inline_enrichment=background_only and would ignore the supersedes relationship to %s. Use a supersedes link or evolve the old memory", ErrInvalidRequest, vault, link.TargetID)
			}
		}
	}
	callerProvided := eng.Summary != "" || eng.TypeLabel != "" ||
		len(p.entities) != 0 || len(p.relationships) != 0 || len(links) != 0
	p.skipEnrichment = mode == "disabled" || (mode == "caller_only" && callerProvided)
	eng.Associations, err = parseWriteAssociations(req.Associations, links, now)
	if err != nil {
		return preparedWrite{}, err
	}
	eng.InitialSpace, err = e.validateClientEmbeddingDim(ctx, ws, req.Embedding)
	if err != nil {
		return preparedWrite{}, err
	}
	eng.Embedding = slices.Clone(req.Embedding)
	eng.CallerVector = e.callerVector(eng.Embedding)
	return p, nil
}

func parseWriteAssociations(associations []mbp.Association, links []mbp.InlineRelationship, now time.Time) ([]storage.Association, error) {
	edges := make([]storage.Association, 0, len(associations)+len(links))
	for _, a := range associations {
		target, err := storage.ParseULID(a.TargetID)
		if err != nil {
			return nil, fmt.Errorf("%w: association target_id %q: %v", ErrInvalidID, a.TargetID, err)
		}
		edges = append(edges, storage.Association{
			TargetID: target, RelType: storage.RelType(a.RelType),
			Weight: a.Weight, Confidence: a.Confidence,
			CreatedAt: time.Unix(0, a.CreatedAt), LastActivated: a.LastActivated,
		})
	}
	for _, link := range links {
		target, err := storage.ParseULID(link.TargetID)
		if err != nil {
			return nil, fmt.Errorf("%w: relationship target_id %q: %v", ErrInvalidID, link.TargetID, err)
		}
		relType, _ := storage.LookupRelType(strings.ToLower(strings.TrimSpace(link.Relation)))
		edges = append(edges, storage.Association{
			TargetID: target, RelType: relType,
			Weight: link.Weight, Confidence: 1, CreatedAt: now,
		})
	}
	return edges, nil
}

func (e *Engine) reinforceDuplicate(ctx context.Context, ws [8]byte, eng *storage.Engram) *mbp.WriteResponse {
	if e.shouldDedupReinforce(eng.ID) {
		_ = e.store.TouchAccess(ctx, ws, eng.ID)
	}
	return &mbp.WriteResponse{ID: eng.ID.String(), CreatedAt: eng.CreatedAt.UnixNano(), Hint: "duplicate_content"}
}

func (e *Engine) persistInline(ctx context.Context, p *preparedWrite) {
	id := p.eng.ID
	var flags uint16
	if len(p.eng.Embedding) > 0 {
		if err := e.hnswRegistry.Insert(ctx, p.ws, id, p.eng.Embedding); err != nil {
			slog.Warn("engine: client embedding not inserted into HNSW", "id", id.String(), "err", err)
		} else {
			flags |= plugin.DigestEmbed
		}
	}
	if p.eng.Summary != "" {
		flags |= plugin.DigestSummarized
	}
	if p.eng.TypeLabel != "" {
		flags |= plugin.DigestClassified
	}
	if p.skipEnrichment {
		flags |= plugin.DigestEnrich
	}
	if len(p.entities) != 0 && e.linkInlineEntities(ctx, p.ws, id, p.entities) {
		flags |= plugin.DigestEntities
	}
	if len(p.relationships) != 0 && e.writeInlineRelationships(ctx, p.ws, id, p.relationships) {
		flags |= plugin.DigestRelationships
	}
	if flags != 0 {
		if err := e.store.SetDigestFlag(ctx, p.ws, id, flags); err != nil {
			slog.Warn("engine: failed to record inline enrichment", "id", id.String(), "flags", flags, "err", err)
		}
	}
}

func (e *Engine) linkInlineEntities(ctx context.Context, ws [8]byte, id storage.ULID, entities []mbp.InlineEntity) bool {
	linked := make([]string, 0, len(entities))
	for _, entity := range entities {
		typ := strings.ToLower(strings.TrimSpace(entity.Type))
		if typ == "" {
			typ = "other"
		}
		record := storage.EntityRecord{Name: entity.Name, Type: typ, Confidence: 1}
		if err := e.store.UpsertEntityRecord(ctx, ws, record, "inline"); err != nil {
			slog.Warn("engine: failed to store inline entity", "id", id.String(), "name", entity.Name, "err", err)
			continue
		}
		if err := e.store.WriteEntityEngramLink(ctx, ws, id, entity.Name); err != nil {
			slog.Warn("engine: failed to link inline entity", "id", id.String(), "name", entity.Name, "err", err)
			continue
		}
		linked = append(linked, entity.Name)
	}

	complete := len(linked) == len(entities)
	for i, from := range linked {
		for _, to := range linked[i+1:] {
			if err := e.store.IncrementEntityCoOccurrence(ctx, ws, from, to); err != nil {
				slog.Warn("engine: failed to count co-occurrence", "id", id.String(), "from", from, "to", to, "err", err)
				complete = false
			}
			record := storage.RelationshipRecord{FromEntity: from, ToEntity: to, RelType: "co_occurs_with", Weight: 0.3, Source: "co-occurrence"}
			if err := e.store.UpsertRelationshipRecord(ctx, ws, id, record); err != nil {
				slog.Warn("engine: failed to store co-occurrence", "id", id.String(), "from", from, "to", to, "err", err)
				complete = false
			}
		}
	}
	return complete
}

func (e *Engine) writeInlineRelationships(ctx context.Context, ws [8]byte, id storage.ULID, relationships []mbp.InlineEntityRelationship) bool {
	if err := e.store.RequireEngram(ws, id); err != nil {
		slog.Warn("engine: missing engram for inline relationships", "id", id.String(), "err", err)
		return false
	}
	written := 0
	for _, rel := range relationships {
		if rel.FromEntity == "" || rel.ToEntity == "" || rel.RelType == "" {
			continue
		}
		weight := rel.Weight
		if weight <= 0 {
			weight = 0.9
		}
		record := storage.RelationshipRecord{
			FromEntity: rel.FromEntity, ToEntity: rel.ToEntity,
			RelType: rel.RelType, Weight: weight, Source: "inline",
		}
		if err := e.store.UpsertRelationshipRecord(ctx, ws, id, record); err != nil {
			slog.Warn("engine: failed to store inline relationship", "id", id.String(), "from", rel.FromEntity, "to", rel.ToEntity, "rel_type", rel.RelType, "err", err)
			continue
		}
		written++
	}
	return written == len(relationships)
}

func (e *Engine) finishWrite(ctx context.Context, p *preparedWrite) {
	e.persistInline(ctx, p)
	if err := e.store.WriteVaultName(p.ws, p.vault); err != nil {
		slog.Warn("engine: failed to persist vault name", "vault", p.vault, "err", err)
	}
	eng := p.eng
	e.submitContradictions(p.ws, eng)
	if e.coherence != nil {
		e.coherence.GetOrCreate(p.vault).RecordWrite(eng.Confidence)
	}
	e.enqueueNovelty(p)
	e.enqueueAssociations(p.ws, eng)
	if e.triggers != nil {
		e.triggers.NotifyWrite(wsVaultID(p.ws), eng, true)
	}
	if fn, ok := e.onWrite.Load().(func()); ok && fn != nil {
		fn()
	}
	metrics.EngineWritesTotal.Inc()
	observeWriteFloor(p.vault, p.mode, eng)
}

func (e *Engine) submitContradictions(ws [8]byte, eng *storage.Engram) {
	_, worker, _ := e.cogWorkers()
	if worker == nil {
		return
	}
	assocs := make([]cognitive.ContradictAssoc, len(eng.Associations))
	for i, assoc := range eng.Associations {
		assocs[i] = cognitive.ContradictAssoc{
			EngramID: eng.ID, TargetID: assoc.TargetID,
			TargetHash: hashString(assoc.TargetID.String()), RelType: uint16(assoc.RelType),
		}
	}
	worker.Submit(cognitive.ContradictItem{
		WS: ws, EngramID: eng.ID, ConceptHash: hashString(eng.Concept), Associations: assocs,
		OnFound: func(ev cognitive.ContradictionEvent) {
			if e.triggers != nil {
				e.triggers.NotifyContradiction(wsVaultID(ws), ws, storage.ULID(ev.EngramA), storage.ULID(ev.EngramB), ev.Severity, "relation_matrix")
			}
			_, _, confidence := e.cogWorkers()
			if confidence != nil {
				for _, id := range [][16]byte{ev.EngramA, ev.EngramB} {
					confidence.Submit(cognitive.ConfidenceUpdate{
						WS: ws, EngramID: id, Evidence: cognitive.EvidenceContradiction, Source: "contradiction_detected",
					})
				}
			}
		},
	})
}

func (e *Engine) enqueueNovelty(p *preparedWrite) {
	if e.noveltyDet == nil {
		return
	}
	job := noveltyJob{
		wsPrefix: p.ws, id: p.eng.ID, vaultID: wsVaultID(p.ws),
		concept: p.eng.Concept, content: p.eng.Content, vaultName: p.vault,
	}
	e.noveltyPending.Add(1)
	select {
	case <-e.stopCtx.Done():
		e.noveltyPending.Add(-1)
	case e.noveltyJobs <- job:
	default:
		e.noveltyPending.Add(-1)
		e.noveltyJobsDropped.Add(1)
		metrics.NoveltyDropsTotal.Inc()
	}
}

func (e *Engine) enqueueAssociations(ws [8]byte, eng *storage.Engram) {
	if e.autoAssoc != nil && len(eng.Tags) > 0 {
		e.autoAssoc.Enqueue(autoassoc.Job{WSPrefix: ws, NewID: eng.ID, Tags: eng.Tags})
	}
	if len(eng.Embedding) == 0 {
		return
	}
	if e.neighborWorker != nil {
		e.neighborWorker.EnqueueNeighborJob(autoassoc.NeighborJob{WS: ws, ID: eng.ID, Embedding: eng.Embedding})
	}
	if e.goalLinkWorker != nil && eng.MemoryType == storage.TypeGoal {
		e.goalLinkWorker.EnqueueGoalJob(autoassoc.GoalJob{
			WS: ws, ID: eng.ID, Embedding: eng.Embedding,
		})
	}
}
