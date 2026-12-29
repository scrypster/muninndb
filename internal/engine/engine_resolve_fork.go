package engine

import (
	"context"
	"errors"

	"github.com/oklog/ulid/v2"
	"github.com/scrypster/muninndb/internal/app"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func (e *Engine) ResolveFork(ctx context.Context, req *mbp.ResolveForkRequest) (*mbp.ResolveForkResponse, error) {
	if err := e.refuseWrite(ctx); err != nil {
		if errors.Is(err, ErrAppendForbidden) {
			return nil, app.WrapError(app.CodePermissionDenied, err.Error(), err)
		}
		return nil, err
	}
	mode, _ := ctx.Value(auth.ContextMode).(string)
	spec, _ := app.DefaultCatalog().Lookup("resolve_fork")
	if err := app.DefaultCatalog().Authorize(spec, mode, false); err != nil {
		return nil, err
	}
	if req == nil || !auth.IsValidVaultName(req.Vault) {
		return nil, app.InvalidArgument("a valid vault is required", "vault")
	}
	if pinned, _ := ctx.Value(auth.ContextVault).(string); pinned != "" && pinned != req.Vault {
		return nil, app.NewError(app.CodePermissionDenied, "vault does not match credential")
	}
	plan, err := parseForkResolution(req)
	if err != nil {
		return nil, err
	}
	ws, release, err := e.vaults.BeginWrite(req.Vault)
	if err != nil {
		return nil, err
	}
	defer release()
	plan.KeepDescendants, err = e.store.ForkKeepDescendants(ctx, ws, plan.Root, plan.Keep)
	if err == nil {
		unlock := e.lockSupersedeTargets(ws, plan.Targets())
		defer unlock()
		err = e.store.ResolveFork(e.withWriterIdentity(ctx), ws, plan)
	}
	switch {
	case errors.Is(err, mbp.ErrNotLeader):
		return nil, app.Classify(err)
	case errors.Is(err, storage.ErrNotFound):
		return nil, app.NotFound("fork or branch not found", err)
	case errors.Is(err, storage.ErrForkChanged):
		return nil, app.Conflict(err.Error(), err)
	case err != nil:
		return nil, err
	}
	return &mbp.ResolveForkResponse{LineageID: plan.Root.String(), KeepID: plan.Keep.String(), Action: req.Action}, nil
}

func parseForkID(raw string) (storage.ULID, error) {
	id, err := ulid.ParseStrict(raw)
	return storage.ULID(id), err
}

func parseForkResolution(req *mbp.ResolveForkRequest) (storage.ForkResolution, error) {
	var plan storage.ForkResolution
	var err error
	plan.Root, err = parseForkID(req.LineageID)
	if err != nil || plan.Root == (storage.ULID{}) {
		return plan, app.InvalidArgument("lineage_id must identify the forked predecessor", "lineage_id")
	}
	plan.Keep, err = parseForkID(req.KeepID)
	if err != nil || plan.Keep == (storage.ULID{}) || plan.Keep == plan.Root {
		return plan, app.InvalidArgument("keep_id must identify a distinct successor", "keep_id")
	}
	var ids []string
	switch req.Action {
	case "unlink":
		if len(req.UnlinkIDs) == 0 || len(req.RetireIDs) != 0 {
			return plan, app.InvalidArgument("unlink requires unlink_ids and forbids retire_ids", "unlink_ids")
		}
		ids = req.UnlinkIDs
	case "retire_other":
		if len(req.RetireIDs) == 0 || len(req.UnlinkIDs) != 0 {
			return plan, app.InvalidArgument("retire_other requires retire_ids and forbids unlink_ids", "retire_ids")
		}
		plan.Retire = true
		ids = req.RetireIDs
	default:
		return plan, app.InvalidArgument("action must be unlink or retire_other", "action")
	}
	seen := map[storage.ULID]bool{plan.Root: true, plan.Keep: true, {}: true}
	for _, raw := range ids {
		id, err := parseForkID(raw)
		if err != nil || seen[id] {
			return plan, app.InvalidArgument("expected distinct rival IDs excluding lineage_id and keep_id")
		}
		seen[id] = true
		plan.Rivals = append(plan.Rivals, id)
	}
	return plan, nil
}
