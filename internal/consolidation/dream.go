package consolidation

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// DreamOpts configures a dream consolidation pass.
type DreamOpts struct {
	DryRun bool
	Force  bool   // bypass trigger gates
	Scope  string // limit to single vault ("" = all vaults)
}

// DreamReport collects results across all vaults for a single dream run.
type DreamReport struct {
	Reports       []*ConsolidationReport
	Skipped       []string // vault names skipped (legal, no LLM, etc.)
	TotalDuration time.Duration
}

// DreamOnce runs a single dream consolidation pass across vaults.
func (w *Worker) DreamOnce(ctx context.Context, opts DreamOpts) (*DreamReport, error) {
	start := time.Now()
	dreport := &DreamReport{}

	// TODO: enforce trigger gates (time >= 12h + volume >= 3 engrams) when Force is false.
	// ReadDreamState/WriteDreamState are implemented but gate logic is deferred to PR #2.

	// Resolve which vaults to process.
	var vaults []string
	if opts.Scope != "" {
		vaults = []string{opts.Scope}
	} else {
		var err error
		vaults, err = w.Engine.ListVaults(ctx)
		if err != nil {
			return nil, fmt.Errorf("dream: list vaults: %w", err)
		}
	}

	if len(vaults) == 0 {
		slog.Info("dream: no vaults to process")
		dreport.TotalDuration = time.Since(start)
		return dreport, nil
	}

	store := w.Engine.Store()

	dw := *w
	dw.DryRun = opts.DryRun

	for _, vault := range vaults {
		if err := ctx.Err(); err != nil {
			return dreport, fmt.Errorf("dream: context cancelled: %w", err)
		}

		wsPrefix := store.ResolveVaultPrefix(vault)

		report := &ConsolidationReport{
			Vault:     vault,
			StartedAt: time.Now(),
			DryRun:    opts.DryRun,
		}

		// Phase 0: Orient
		summary, candidates, err := scanDedupVault(ctx, store, wsPrefix, vault)
		if err != nil {
			slog.Warn("dream: phase 0 (orient) failed", "vault", vault, "error", err)
			report.Errors = append(report.Errors, "phase0_orient: "+err.Error())
			report.Duration = time.Since(report.StartedAt)
			dreport.Reports = append(dreport.Reports, report)
			continue
		}
		report.Orient = summary

		// Skip legal vaults entirely.
		if summary.IsLegal {
			report.LegalSkipped = summary.EngramCount
			slog.Info("dream: skipping legal vault (protected)",
				"vault", vault, "engrams", summary.EngramCount)
			dreport.Skipped = append(dreport.Skipped, vault)
			report.Duration = time.Since(report.StartedAt)
			dreport.Reports = append(dreport.Reports, report)
			continue
		}

		// Phase 1: Activation Replay
		if err := dw.runPhase1Replay(ctx, store, wsPrefix, report); err != nil {
			slog.Warn("dream: phase 1 (replay) failed", "vault", vault, "error", err)
			report.Errors = append(report.Errors, "phase1_replay: "+err.Error())
		}

		minSize := dw.MinDedupVaultSize
		if minSize <= 0 {
			minSize = defaultMinDedupVaultSize
		}
		if len(candidates) < minSize {
			slog.Info("dream: skipping phase 2 dedup — vault below minimum size",
				"vault", vault, "engrams_with_embed", len(candidates), "min", minSize)
		} else if err := dw.deduplicate(ctx, store, wsPrefix, report, vault, candidates); err != nil {
			slog.Warn("dream: phase 2 (dedup) failed", "vault", vault, "error", err)
			report.Errors = append(report.Errors, "phase2_dedup: "+err.Error())
		}

		report.Duration = time.Since(report.StartedAt)
		dreport.Reports = append(dreport.Reports, report)

		slog.Info("dream: vault completed", "vault", vault, "duration", report.Duration,
			"merged", report.MergedEngrams)
	}

	dreport.TotalDuration = time.Since(start)
	return dreport, nil
}
