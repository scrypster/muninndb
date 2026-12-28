package consolidation

import (
	"context"
	"strings"

	"github.com/scrypster/muninndb/internal/storage"
)

// VaultSummary is the read-only output of Phase 0 (Orient).
type VaultSummary struct {
	Vault        string
	EngramCount  int
	WithEmbed    int
	AvgRelevance float32
	AvgStability float32
	IsLegal      bool
}

func scanDedupVault(ctx context.Context, store *storage.PebbleStore, ws [8]byte, vault string) (*VaultSummary, []*storage.Engram, error) {
	summary := &VaultSummary{Vault: vault, IsLegal: isLegalVault(vault)}
	var candidates []*storage.Engram
	var relevance, stability float64
	err := store.ScanEngrams(ctx, ws, func(eng *storage.Engram) error {
		summary.EngramCount++
		relevance += float64(eng.Relevance)
		stability += float64(eng.Stability)
		if len(eng.Embedding) != 0 && eng.State != storage.StateArchived && eng.State != storage.StateSoftDeleted {
			candidates = append(candidates, eng)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	summary.WithEmbed = len(candidates)
	if n := float64(summary.EngramCount); n > 0 {
		summary.AvgRelevance = float32(relevance / n)
		summary.AvgStability = float32(stability / n)
	}
	return summary, candidates, nil
}

// isLegalVault returns true if the vault is the "legal" vault or uses the legal prefix convention.
// Matches: "legal", "legal:contracts", "legal/docs" — but NOT "paralegal" or "illegal".
func isLegalVault(vault string) bool {
	v := strings.ToLower(vault)
	return v == "legal" || strings.HasPrefix(v, "legal:") || strings.HasPrefix(v, "legal/")
}
