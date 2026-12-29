package storage

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/scrypster/muninndb/internal/prefix"
)

func (ps *PebbleStore) ImportVaultData(
	ctx context.Context,
	ws [8]byte,
	vaultName string,
	opts ImportOpts,
	r io.Reader,
) (*ExportResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var archive vaultArchive
	defer archive.close()
	if err := archive.read(ctx, r, opts); err != nil {
		return nil, fmt.Errorf("import: %w", err)
	}
	if err := archive.validate(ctx, ws, opts); err != nil {
		return nil, fmt.Errorf("import: %w", err)
	}
	if err := ps.checkCopyTarget(ws, archive.width, archive.manifest.EmbedderModel); err != nil {
		return nil, fmt.Errorf("import: %w", err)
	}
	if archive.size == 0 {
		return &ExportResult{}, nil
	}
	var resetAt time.Time
	if opts.ResetMetadata || archive.manifest.ResetMetadata {
		resetAt = ps.now()
	}
	defer ps.resetRetired(ws)
	defer func() {
		if err := ps.resetVaultCount(ws); err != nil {
			slog.Warn("import: vault count reset failed", "vault", vaultName, "err", err)
		}
	}()
	return ps.applyArchive(ctx, ws, &archive, resetAt)
}

func (ps *PebbleStore) applyArchive(ctx context.Context, ws [8]byte, archive *vaultArchive, resetAt time.Time) (*ExportResult, error) {
	populated, err := ps.vaultHasEngrams(ws)
	if err != nil {
		return nil, err
	}
	plan := vaultCopy{
		target:      ws,
		merge:       true,
		fromArchive: true,
		skipped:     make(map[ULID]bool),
		width:       archive.width,
		model:       []byte(archive.manifest.EmbedderModel),
		resetAt:     resetAt,
	}
	if err := ps.prepareSpaceCopy(&plan, archive.active); err != nil {
		return nil, err
	}
	plan.archiveCallers = archive.callers
	src := archiveRecords{
		ctx:     ctx,
		records: archive.sections[prefix.Engram].reader(ws),
		vectors: archive.sections[prefix.Embedding].reader(ws),
	}
	result, err := ps.copyRecords(ctx, plan, src, nil)
	if err != nil {
		return &result, err
	}
	for _, p := range vaultScopedExportPrefixes {
		section := archive.sections[p]
		if p == prefix.EmbedModel || p == prefix.Engram || p == prefix.Meta || p == prefix.Embedding || section.size == 0 {
			continue
		}
		if populated {
			switch p {
			case prefix.FTSPosting, prefix.Trigram, prefix.FTSStats, prefix.TermStats, prefix.FTSVersion, prefix.HNSWNode, prefix.Coherence, prefix.VaultWeights, prefix.BucketMigration:
				continue
			}
		}
		reader := section.reader(ws)
		n, err := ps.copyIndex(ctx, plan, populated, reader.scan)
		if err != nil {
			return &result, fmt.Errorf("import prefix 0x%02x: %w", p, err)
		}
		result.TotalKeys += n
	}
	return &result, nil
}
