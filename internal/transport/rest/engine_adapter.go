package rest

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/scrypster/muninndb/internal/app"
	"github.com/scrypster/muninndb/internal/cognitive"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/engine/vaultjob"
	hnswpkg "github.com/scrypster/muninndb/internal/index/hnsw"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
	mbp "github.com/scrypster/muninndb/internal/transport/mbp"
)

// RESTEngineWrapper wraps the Engine to adapt it for the REST interface.
// All methods accept a context and pass it through to the engine.
type RESTEngineWrapper struct {
	engine   *engine.Engine
	hnswReg  *hnswpkg.Registry
	enricher plugin.EnrichPlugin
}

// NewEngineWrapper returns an EngineAPI backed by eng with optional HNSW stat injection.
func NewEngineWrapper(eng *engine.Engine, hnswReg *hnswpkg.Registry) EngineAPI {
	return &RESTEngineWrapper{engine: eng, hnswReg: hnswReg}
}

// SetEnricher configures the enrichment plugin used by RetryEnrich.
func (w *RESTEngineWrapper) SetEnricher(ep plugin.EnrichPlugin) {
	w.enricher = ep
}

func (w *RESTEngineWrapper) Hello(ctx context.Context, req *HelloRequest) (*HelloResponse, error) {
	return w.engine.Hello(ctx, req)
}

func (w *RESTEngineWrapper) Write(ctx context.Context, req *WriteRequest) (*WriteResponse, error) {
	return w.engine.Write(ctx, req)
}

func (w *RESTEngineWrapper) WriteBatch(ctx context.Context, reqs []*WriteRequest) ([]*WriteResponse, []error) {
	return w.engine.WriteBatch(ctx, reqs)
}

func (w *RESTEngineWrapper) Read(ctx context.Context, req *ReadRequest) (*ReadResponse, error) {
	return w.engine.Read(ctx, req)
}

func (w *RESTEngineWrapper) Activate(ctx context.Context, req *ActivateRequest) (*ActivateResponse, error) {
	return w.engine.Activate(ctx, req)
}

func (w *RESTEngineWrapper) Link(ctx context.Context, req *mbp.LinkRequest) (*LinkResponse, error) {
	return w.engine.Link(ctx, req)
}

func (w *RESTEngineWrapper) Forget(ctx context.Context, req *ForgetRequest) (*ForgetResponse, error) {
	return w.engine.Forget(ctx, req)
}

func (w *RESTEngineWrapper) Stat(ctx context.Context, req *StatRequest) (*StatResponse, error) {
	resp, err := w.engine.Stat(ctx, req)
	if err != nil {
		return nil, err
	}
	if w.hnswReg != nil {
		vault := req.Vault
		if vault == "" && !req.ServerWide {
			vault = "default" // the scope engine.Stat answered for
		}
		if vault != "" {
			ws, _, err := w.engine.Store().ResolveVault(vault)
			if err != nil {
				return nil, err
			}
			resp.IndexSize = w.hnswReg.VaultVectorBytes(ws)
		} else {
			resp.IndexSize = w.hnswReg.TotalVectorBytes()
		}
	}
	return resp, nil
}

func (w *RESTEngineWrapper) ListEngrams(ctx context.Context, req *ListEngramsRequest) (*ListEngramsResponse, error) {
	params := engine.ListEngramsParams{
		Vault:   req.Vault,
		Limit:   req.Limit,
		Offset:  req.Offset,
		Sort:    req.Sort,
		Tags:    req.Tags,
		State:   req.State,
		MinConf: req.MinConf,
		MaxConf: req.MaxConf,
	}

	if req.Since != "" {
		if t, err := time.Parse(time.RFC3339, req.Since); err == nil {
			params.Since = t
		}
	}
	if req.Before != "" {
		if t, err := time.Parse(time.RFC3339, req.Before); err == nil {
			params.Before = t
		}
	}

	result, err := w.engine.ListEngrams(ctx, params)
	if err != nil {
		return nil, err
	}

	engrams := make([]EngramItem, len(result.Engrams))
	for i, eng := range result.Engrams {
		engrams[i] = EngramItem{
			ID:         eng.ID.String(),
			Concept:    eng.Concept,
			Content:    eng.Content,
			Confidence: eng.Confidence,
			Tags:       eng.Tags,
			Vault:      req.Vault,
			CreatedAt:  eng.CreatedAt.Unix(),
			EmbedDim:   uint8(eng.EmbedDim),
		}
	}
	return &ListEngramsResponse{
		Engrams: engrams,
		Total:   result.Total,
		Limit:   req.Limit,
		Offset:  req.Offset,
	}, nil
}

func (w *RESTEngineWrapper) GetEngramLinks(ctx context.Context, req *GetEngramLinksRequest) (*GetEngramLinksResponse, error) {
	vault := req.Vault
	if vault == "" {
		vault = "default"
	}
	assocs, err := w.engine.GetAssociations(ctx, vault, req.ID, 50)
	if err != nil {
		return nil, err
	}
	links := make([]AssociationItem, len(assocs))
	for i, a := range assocs {
		links[i] = AssociationItem{
			TargetID:          a.TargetID.String(),
			RelType:           uint16(a.RelType),
			Weight:            a.Weight,
			CoActivationCount: a.CoActivationCount,
			RestoredAt:        int64(a.RestoredAt),
		}
	}
	return &GetEngramLinksResponse{Links: links}, nil
}

func (w *RESTEngineWrapper) ListVaults(ctx context.Context) ([]string, error) {
	names, err := w.engine.ListVaults(ctx)
	if err != nil || len(names) == 0 {
		return []string{"default"}, nil
	}
	return names, nil
}

func (w *RESTEngineWrapper) GetSession(ctx context.Context, req *GetSessionRequest) (*GetSessionResponse, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	offset := req.Offset
	if offset < 0 {
		offset = 0
	}
	var before *storage.ULID
	if req.Before != "" {
		u, err := storage.ParseULID(req.Before)
		if err != nil {
			return nil, app.InvalidArgument(fmt.Sprintf("invalid 'before' cursor: %v", err), "before")
		}
		before = &u
	}
	res, err := w.engine.SessionPagedBefore(ctx, req.Vault, req.Since, before, offset, limit)
	if err != nil {
		return nil, err
	}
	entries := make([]SessionItem, 0, len(res.Writes))
	for _, wr := range res.Writes {
		entries = append(entries, SessionItem{
			ID:        wr.ID,
			Concept:   wr.Concept,
			CreatedAt: wr.At.Unix(),
		})
	}
	truncated := offset+len(entries) < res.Total
	nextBefore := ""
	if truncated && len(entries) > 0 {
		nextBefore = entries[len(entries)-1].ID
	}
	return &GetSessionResponse{
		Entries:    entries,
		Total:      res.Total,
		Offset:     offset,
		Limit:      limit,
		Truncated:  truncated,
		NextBefore: nextBefore,
	}, nil
}

func (w *RESTEngineWrapper) GetEntityTimelinePage(ctx context.Context, vault, entityName string, afterCreatedAt time.Time, afterID string, maxCreatedAt time.Time, maxID string, limit int) (*engine.EntityTimeline, error) {
	return w.engine.GetEntityTimelinePage(ctx, vault, entityName, afterCreatedAt, afterID, maxCreatedAt, maxID, limit)
}

func (w *RESTEngineWrapper) VaultIncarnation(vault string) string {
	return w.engine.VaultIncarnation(vault)
}

func (w *RESTEngineWrapper) GetActivityCounts(ctx context.Context, req *ActivityCountsRequest) (*ActivityCountsResponse, error) {
	dailyCounts, err := w.engine.ActivityCounts(ctx, req.Vault, req.Since, req.Until)
	if err != nil {
		return nil, err
	}
	items := make([]ActivityCountItem, len(dailyCounts))
	for i, dc := range dailyCounts {
		items[i] = ActivityCountItem{Date: dc.Date, Count: dc.Count}
	}
	return &ActivityCountsResponse{Counts: items}, nil
}

func (w *RESTEngineWrapper) WorkerStats() cognitive.EngineWorkerStats {
	return w.engine.WorkerStats()
}

func (w *RESTEngineWrapper) SubscribeWithDeliver(ctx context.Context, req *mbp.SubscribeRequest, deliver trigger.DeliverFunc) (string, error) {
	return w.engine.SubscribeWithDeliver(ctx, req, deliver)
}

func (w *RESTEngineWrapper) Unsubscribe(ctx context.Context, subID string) error {
	return w.engine.Unsubscribe(ctx, subID)
}

func (w *RESTEngineWrapper) CountEmbedded(ctx context.Context, vault string) int64 {
	return w.engine.CountEmbedded(ctx, vault)
}

func (w *RESTEngineWrapper) RecordAccess(ctx context.Context, vault, id string) error {
	return w.engine.RecordAccess(ctx, vault, id)
}

func (w *RESTEngineWrapper) ClearVault(ctx context.Context, vaultName string) error {
	return w.engine.ClearVault(ctx, vaultName)
}

func (w *RESTEngineWrapper) DeleteVault(ctx context.Context, vaultName string) error {
	return w.engine.DeleteVault(ctx, vaultName)
}

func (w *RESTEngineWrapper) StartClone(ctx context.Context, sourceVault, newName string) (*vaultjob.Job, error) {
	return w.engine.StartClone(ctx, sourceVault, newName)
}

func (w *RESTEngineWrapper) StartMerge(ctx context.Context, sourceVault, targetVault string, deleteSource bool) (*vaultjob.Job, error) {
	return w.engine.StartMerge(ctx, sourceVault, targetVault, deleteSource)
}

func (w *RESTEngineWrapper) GetVaultJob(jobID string) (*vaultjob.Job, bool) {
	return w.engine.GetVaultJob(jobID)
}

func (w *RESTEngineWrapper) ExportVault(ctx context.Context, vaultName, embedderModel string, dimension int, resetMeta bool, wr io.Writer) (*storage.ExportResult, error) {
	return w.engine.ExportVault(ctx, vaultName, embedderModel, dimension, resetMeta, wr)
}

func (w *RESTEngineWrapper) StartImport(ctx context.Context, vaultName, embedderModel string, dimension int, resetMeta bool, r io.Reader) (*vaultjob.Job, error) {
	return w.engine.StartImport(ctx, vaultName, embedderModel, dimension, resetMeta, r)
}

func (w *RESTEngineWrapper) ReindexFTSVault(ctx context.Context, vaultName string) (int64, error) {
	return w.engine.ReindexFTSVault(ctx, vaultName)
}

func (w *RESTEngineWrapper) RebuildVectorIndex(ctx context.Context, vaultName string) error {
	if w.hnswReg == nil {
		return fmt.Errorf("no vector index configured")
	}
	ws, registered, err := w.engine.Store().ResolveVault(vaultName)
	if err != nil {
		return err
	}
	if !registered {
		return engine.ErrVaultNotFound
	}
	return w.hnswReg.RebuildVault(ws)
}

func (w *RESTEngineWrapper) ResetRepairWatermark(ctx context.Context, vaultName string, which engine.RepairWatermarkKind) error {
	return w.engine.ResetRepairWatermark(ctx, vaultName, which)
}

func (w *RESTEngineWrapper) StartReembedVault(ctx context.Context, vaultName, modelName string) (*vaultjob.Job, error) {
	return w.engine.StartReembedVault(ctx, vaultName, modelName)
}

func (w *RESTEngineWrapper) RenameVault(ctx context.Context, oldName, newName string) error {
	return w.engine.RenameVault(ctx, oldName, newName)
}

func (w *RESTEngineWrapper) Checkpoint(destDir string) error {
	return w.engine.Checkpoint(destDir)
}

func (w *RESTEngineWrapper) Observability(ctx context.Context, version string, uptimeSeconds int64) (*engine.ObservabilitySnapshot, error) {
	return w.engine.Observability(ctx, version, uptimeSeconds)
}

func (w *RESTEngineWrapper) GetProcessorStats() []plugin.RetroactiveStats {
	return w.engine.GetProcessorStats()
}

func (w *RESTEngineWrapper) EmbedStats() plugin.RetroactiveStats {
	return w.engine.EmbedStats()
}

// lifecycleStateLabel returns the human-readable label for a storage.LifecycleState.
// Delegates to storage.LifecycleState.String() — the single source of truth.
func lifecycleStateLabel(s storage.LifecycleState) string {
	return s.String()
}

func (w *RESTEngineWrapper) Evolve(ctx context.Context, vault, engramID, newContent, reason string) (*EvolveResponse, error) {
	newID, err := w.engine.Evolve(ctx, vault, engramID, newContent, reason, nil, "")
	if err != nil {
		return nil, err
	}
	return &EvolveResponse{ID: newID.String()}, nil
}

func (w *RESTEngineWrapper) ResolveFork(ctx context.Context, req *ResolveForkRequest) (*ResolveForkResponse, error) {
	return w.engine.ResolveFork(ctx, req)
}

func (w *RESTEngineWrapper) Consolidate(ctx context.Context, vault string, ids []string, mergedContent string) (*ConsolidateResponse, error) {
	res, err := w.engine.Consolidate(ctx, vault, ids, mergedContent)
	if err != nil {
		return nil, err
	}
	return &ConsolidateResponse{
		ID:       res.MergedID.String(),
		Archived: res.Archived,
		Warnings: res.Warnings,
	}, nil
}

func (w *RESTEngineWrapper) Decide(ctx context.Context, vault, decision, rationale string, alternatives, evidenceIDs []string) (*DecideResponse, error) {
	res, err := w.engine.Decide(ctx, vault, decision, rationale, alternatives, evidenceIDs)
	if err != nil {
		return nil, err
	}
	// DecideResponse has no notes field; an engine note (e.g. a concept
	// derived from an over-cap decision) is carried in warnings rather than
	// dropped, so the REST caller is told too without a wire-type change.
	return &DecideResponse{ID: res.ID.String(), Warnings: append(res.Warnings, res.Notes...)}, nil
}

func (w *RESTEngineWrapper) Restore(ctx context.Context, vault, engramID string) (*RestoreResponse, error) {
	eng, err := w.engine.Restore(ctx, vault, engramID)
	if err != nil {
		return nil, err
	}
	return &RestoreResponse{
		ID:       eng.ID.String(),
		Concept:  eng.Concept,
		Restored: true,
		State:    lifecycleStateLabel(eng.State),
	}, nil
}

func (w *RESTEngineWrapper) Traverse(ctx context.Context, vault string, req *TraverseRequest) (*TraverseResponse, error) {
	start := time.Now()
	rels := req.RelTypes
	if len(rels) == 0 {
		rels = req.Relations
	}
	nodes, edges, err := w.engine.Traverse(ctx, vault, req.StartID, req.MaxHops, req.MaxNodes, req.FollowEntities, rels...)
	if err != nil {
		return nil, err
	}
	elapsed := time.Since(start)

	restNodes := make([]TraversalNode, len(nodes))
	for i, n := range nodes {
		restNodes[i] = TraversalNode{
			ID:      n.ID.String(),
			Concept: n.Concept,
			HopDist: n.HopDist,
			Summary: n.Summary,
		}
	}
	restEdges := make([]TraversalEdge, len(edges))
	for i, e := range edges {
		restEdges[i] = TraversalEdge{
			FromID:  e.From.String(),
			ToID:    e.To.String(),
			RelType: e.RelType.Name(),
			Weight:  e.Weight,
		}
	}
	return &TraverseResponse{
		Nodes:          restNodes,
		Edges:          restEdges,
		TotalReachable: len(nodes),
		QueryMs:        float64(elapsed.Microseconds()) / 1000.0,
	}, nil
}

func (w *RESTEngineWrapper) Explain(ctx context.Context, vault string, req *ExplainRequest) (*ExplainResponse, error) {
	data, err := w.engine.Explain(ctx, vault, req.EngramID, req.Query, nil)
	if err != nil {
		return nil, err
	}
	// Components were never mapped here, so the web console's score panel
	// (which reads this endpoint) showed 0 for every factor of every memory.
	c := data.Components
	return &ExplainResponse{
		EngramID:   data.EngramID,
		Concept:    data.Concept,
		FinalScore: data.FinalScore,
		Components: ExplainComponents{
			FullTextRelevance:     float64(c.FullTextRelevance),
			SemanticSimilarity:    float64(c.SemanticSimilarity),
			SemanticSimilarityRaw: float64(c.SemanticSimilarityRaw),
			DecayFactor:           float64(c.DecayFactor),
			HebbianBoost:          float64(c.HebbianBoost),
			TransitionBoost:       float64(c.TransitionBoost),
			EntityBoost:           float64(c.EntityBoost),
			AccessFrequency:       float64(c.AccessFrequency),
			Confidence:            data.Confidence,
		},
		WouldReturn:    data.WouldReturn,
		Threshold:      data.Threshold,
		WithheldReason: data.WithheldReason,
		Note:           data.Note,
	}, nil
}

func (w *RESTEngineWrapper) UpdateState(ctx context.Context, vault, engramID, state, _ string) error {
	return w.engine.UpdateLifecycleState(ctx, vault, engramID, state)
}

func (w *RESTEngineWrapper) UpdateTags(ctx context.Context, vault, engramID string, tags []string) error {
	ulid, err := storage.ParseULID(engramID)
	if err != nil {
		return fmt.Errorf("invalid engram id: %w", err)
	}
	return w.engine.UpdateTags(ctx, vault, ulid, tags)
}

func (w *RESTEngineWrapper) ListDeleted(ctx context.Context, vault string, limit int) (*ListDeletedResponse, error) {
	engrams, err := w.engine.ListDeleted(ctx, vault, limit)
	if err != nil {
		return nil, err
	}
	items := make([]DeletedEngramItem, len(engrams))
	for i, eng := range engrams {
		items[i] = DeletedEngramItem{
			ID:        eng.ID.String(),
			Concept:   eng.Concept,
			DeletedAt: eng.DeletedAt.Unix(),
			Tags:      eng.Tags,
		}
	}
	return &ListDeletedResponse{
		Deleted: items,
		Count:   len(items),
	}, nil
}

func (w *RESTEngineWrapper) RetryEnrich(ctx context.Context, vault, engramID string) (*RetryEnrichResponse, error) {
	if w.enricher == nil {
		return nil, fmt.Errorf("no enrichment plugin configured")
	}
	ulid, err := storage.ParseULID(engramID)
	if err != nil {
		return nil, fmt.Errorf("invalid engram id: %w", err)
	}
	pStore := plugin.NewStoreAdapter(w.engine.Store(), w.hnswReg)
	if err := w.engine.RetryEnrichment(ctx, vault, ulid, pStore, w.enricher); err != nil {
		return nil, err
	}
	return &RetryEnrichResponse{
		EngramID:      engramID,
		PluginsQueued: []string{w.enricher.Name()},
	}, nil
}

func (w *RESTEngineWrapper) ResolveContradiction(ctx context.Context, vault, idA, idB string) error {
	return w.engine.ResolveContradiction(ctx, vault, idA, idB)
}

func (w *RESTEngineWrapper) GetContradictions(ctx context.Context, vault string) (*ContradictionsResponse, error) {
	store := w.engine.Store()
	ws := store.ResolveVaultPrefix(vault)
	pairs, err := store.GetContradictionRecords(ctx, ws)
	if err != nil {
		return nil, err
	}
	concept := func(id storage.ULID) string {
		eng, err := store.GetEngram(ctx, ws, id)
		if err != nil || eng == nil {
			return ""
		}
		return eng.Concept
	}
	items := make([]ContradictionItem, len(pairs))
	for i, pair := range pairs {
		items[i] = ContradictionItem{
			IDa: pair.A.String(), ConceptA: concept(pair.A),
			IDb: pair.B.String(), ConceptB: concept(pair.B),
		}
		if !pair.DetectedAt.IsZero() {
			items[i].DetectedAt = pair.DetectedAt.Unix()
		}
	}
	return &ContradictionsResponse{Contradictions: items}, nil
}

func (w *RESTEngineWrapper) GetGuide(ctx context.Context, vault string) (string, error) {
	statResp, err := w.engine.Stat(ctx, &mbp.StatRequest{Vault: vault})
	if err != nil {
		return "", err
	}
	guide := fmt.Sprintf(`MuninnDB Guide for vault %q

This vault has %d memories stored.

Available operations:
- write: Store new memories (engrams) with concept and content
- activate/recall: Semantic search across stored memories
- evolve: Update an existing memory with new content
- consolidate: Merge multiple related memories into one
- decide: Record a decision with rationale and evidence
- link: Create associations between memories
- traverse: Walk the memory graph from a starting node
- explain: Get scoring details for a specific memory vs query
- forget: Hide a memory from recall until restored or permanently removed
- restore: Recover a soft-deleted memory
- set-state: Change lifecycle state (planning, active, paused, blocked, completed, cancelled, archived)
- list-deleted: List soft-deleted memories by most recent deletion
- contradictions: View detected contradictions between memories
`, vault, statResp.EngramCount)
	return guide, nil
}

func (w *RESTEngineWrapper) ExportGraph(ctx context.Context, vault string, includeEngrams bool) (*engine.ExportGraph, error) {
	return w.engine.ExportGraph(ctx, vault, includeEngrams)
}

func (w *RESTEngineWrapper) GetBatchEngramLinks(ctx context.Context, req *BatchGetEngramLinksRequest) (*BatchGetEngramLinksResponse, error) {
	vault := req.Vault
	if vault == "" {
		vault = "default"
	}
	maxPerNode := req.MaxPerNode
	if maxPerNode <= 0 {
		maxPerNode = 50
	}
	assocMap, err := w.engine.GetAssociationsBatch(ctx, vault, req.IDs, maxPerNode)
	if err != nil {
		return nil, err
	}
	result := make(map[string][]AssociationItem, len(assocMap))
	for srcID, assocs := range assocMap {
		items := make([]AssociationItem, len(assocs))
		for i, a := range assocs {
			items[i] = AssociationItem{
				TargetID:          a.TargetID.String(),
				RelType:           uint16(a.RelType),
				Weight:            a.Weight,
				CoActivationCount: a.CoActivationCount,
				RestoredAt:        int64(a.RestoredAt),
			}
		}
		result[srcID] = items
	}
	return &BatchGetEngramLinksResponse{Links: result}, nil
}

func (w *RESTEngineWrapper) VaultSpaceStatus(ctx context.Context, name string) (engine.SpaceStatus, error) {
	return w.engine.VaultSpaceStatus(ctx, name)
}

func (w *RESTEngineWrapper) RollbackVaultSpace(ctx context.Context, name string) (engine.SpaceStatus, error) {
	return w.engine.RollbackVaultSpace(ctx, name)
}
