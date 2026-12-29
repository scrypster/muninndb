package engine

import (
	"context"
	"fmt"
)

// RepairWatermarkKind names which per-vault repair watermark #761's operator
// reset targets.
type RepairWatermarkKind string

const (
	// RepairWatermarkEvolve is the 0x2B evolve entity-link repair mark (#681).
	RepairWatermarkEvolve RepairWatermarkKind = "evolve"
	// RepairWatermarkAssocWeight is the 0x2E pre-fix full-weight association
	// repair mark (#756).
	RepairWatermarkAssocWeight RepairWatermarkKind = "assoc_weight"
	// RepairWatermarkAll resets both.
	RepairWatermarkAll RepairWatermarkKind = "all"
)

// ErrUnknownRepairWatermark reports an unrecognized RepairWatermarkKind.
var ErrUnknownRepairWatermark = fmt.Errorf("unknown repair watermark target, want %q, %q, or %q",
	RepairWatermarkEvolve, RepairWatermarkAssocWeight, RepairWatermarkAll)

func (e *Engine) ResetRepairWatermark(ctx context.Context, vaultName string, which RepairWatermarkKind) error {
	if !e.beginVaultOp() {
		return fmt.Errorf("engine is shutting down")
	}
	defer e.endVaultOp()

	_, release, err := e.beginRegisteredVault(vaultName)
	if err != nil {
		return fmt.Errorf("reset repair watermark: %w", err)
	}
	defer release()

	return fmt.Errorf("repair watermarks only exist on legacy storage")
}
