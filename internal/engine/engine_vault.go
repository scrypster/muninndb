package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine/vaultjob"
	"github.com/scrypster/muninndb/internal/storage"
)

type typedSentinelError struct {
	msg      string
	notFound bool
	invalid  bool
	conflict bool
}

func (e typedSentinelError) Error() string         { return e.msg }
func (e typedSentinelError) NotFound() bool        { return e.notFound }
func (e typedSentinelError) InvalidArgument() bool { return e.invalid }
func (e typedSentinelError) Conflict() bool        { return e.conflict }

// ErrVaultNotFound is returned when an operation references a vault that does not exist.
// Use errors.Is to check for this error in callers.
var ErrVaultNotFound error = typedSentinelError{msg: "vault not found", notFound: true}

// ErrEngramNotFound is returned when an operation references an engram that does not exist.
// Use errors.Is to check for this error in callers.
var ErrEngramNotFound error = typedSentinelError{msg: "engram not found", notFound: true}

// ErrInvalidArgument is returned when a caller-supplied scalar is out of the
// representable range (NaN, Inf, etc.). REST/gRPC handlers map it to 400/INVALID_ARGUMENT.
// Use errors.Is to check for this error in callers.
var ErrInvalidArgument error = typedSentinelError{msg: "invalid argument", invalid: true}

// ErrSelfContradiction is returned when AdjustConfidence is asked to mark an
// engram as contradicting itself (id == other with hasContra=true). The
// contradiction graph is irreflexive by construction.
var ErrSelfContradiction = errors.New("self-contradiction rejected")

// ErrEngramSoftDeleted is returned when an operation targets an engram that has
// been soft-deleted. Use errors.Is to check for this error in callers.
var ErrEngramSoftDeleted = errors.New("engram is soft-deleted")

// ErrEngramArchived is returned when an operation targets an engram that has
// been archived. Use errors.Is to check for this error in callers.
var ErrEngramArchived = errors.New("engram is archived")

// ErrVaultNameCollision is returned when a rename or clone targets a vault name
// that already exists. Use errors.Is to check for this error in callers.
var ErrVaultNameCollision = storage.ErrVaultNameCollision

// ErrInvalidID is returned when a caller passes an ID that cannot be parsed as
// a valid ULID. Use errors.Is to check for this error in callers; REST handlers
// map it to HTTP 400 Bad Request.
var ErrInvalidID error = typedSentinelError{msg: "invalid engram id", invalid: true}

func (e *Engine) VaultIncarnation(vault string) string {
	if e == nil || e.store == nil {
		return ""
	}
	return e.store.VaultIncarnation(vault)
}

// ErrInvalidRequest is returned when a caller passes a field value that is
// syntactically valid but semantically out of range (e.g. a CreatedAt timestamp
// that is before the project epoch or too far in the future). REST handlers map
// it to HTTP 422 Unprocessable Entity.
var ErrInvalidRequest = errors.New("invalid request")

// ErrAppendForbidden is returned when an append-mode credential attempts an
// operation that modifies or deletes an EXISTING engram, entity, or lease.
// Append-mode may create new memories and read; it may not destroy or overwrite.
// Enforced here at the engine (via refuseAppend) so the guarantee holds on every
// transport — the MCP dispatch gate alone would leave REST/gRPC/MBP open.
var ErrAppendForbidden = errors.New("append-mode credential cannot modify or delete existing memories")

// refuseAppend returns ErrAppendForbidden when the request credential is
// append-mode. EVERY engine method that modifies or deletes an existing engram/
// entity/lease/enrichment must call this at its top. It is the single chokepoint
// for the append guarantee at the engine layer; TestAppendMode_RefusesEveryDestructiveOp
// exercises each such method so a newly-added destructive method missing this
// call fails CI (principle #6: pin the derived guarantee, don't trust a blacklist).
//
// Accepted residuals — all reinforcement, never destruction. refuseAppend guards
// the destructive surface (overwrite/evolve/archive/re-trust/delete of existing
// content/confidence/state/tags/lifecycle); it deliberately does NOT guard the
// "strengthens with use" side effects that both the write and read paths drive on
// EXISTING engrams:
//   - additive remember on a content-hash duplicate → TouchAccess (#682).
//   - the read path (Read/Activate/recall) under an append credential is NOT
//     forced read-only (resolveReadOnly forces it only for observe), so it drives
//     RecordFeedback (an inert per-vault weight update — see
//     internal/scoring/deadloop_characterization_test.go), TouchAccess (access
//     count / last-access), and Hebbian LTP + PAS on existing associations.
//
// None overwrite content/confidence/state/tags/lifecycle or delete — they only
// reinforce, which is the product promise's first word. Documented identically on
// auth.ModeAppend. (If future work needs append reads to leave existing state
// byte-identical, force resolveReadOnly for append too; today it does not.)
//
// One conditional caller: Write and WriteBatch are additive and do not call
// this at their top, but a write that declares an inline `supersedes` retires
// the memory it names, so that write calls it (refuseInlineSupersedesForAppend,
// COG-38) before anything else it does.
//
// Scope note on the census: TestAppendMode_MethodCensus forces every exported
// method into a bucket (real anti-rot — it caught Restore/PruneVault), but it does
// not behaviorally prove the read-only/infra members are non-destructive; that
// classification is a human judgment. More rot-resistant than a checklist, not
// structurally rot-proof.
func (e *Engine) refuseAppend(ctx context.Context) error {
	if auth.AppendFromContext(ctx) {
		return ErrAppendForbidden
	}
	return nil
}

func (e *Engine) lockVaultForJob(name string) (func(), error) {
	mu := e.getVaultMutex(name)
	if !mu.TryLock() {
		return nil, fmt.Errorf("vault %q: %w", name, auth.ErrVaultBusy)
	}
	if e.jobManager.HasActiveJobUsing(name, nil) {
		mu.Unlock()
		return nil, fmt.Errorf("vault %q: %w", name, ErrVaultJobActive)
	}
	return mu.Unlock, nil
}

// ClearVault removes all memories from a vault. The vault name remains registered.
// It evicts all in-memory state (HNSW, novelty fingerprints, coherence
// counters, activity tracking).
func (e *Engine) ClearVault(ctx context.Context, vaultName string) error {
	if err := e.refuseWrite(ctx); err != nil {
		return err
	}
	if !e.beginVaultOp() {
		return fmt.Errorf("engine is shutting down")
	}
	defer e.endVaultOp()

	opCtx, stop := e.vaultOpContext(ctx)
	defer stop()

	_, release, err := e.vaults.BeginReset(vaultName)
	if err != nil {
		return err
	}
	defer release()
	return e.vaultOpError(e.clearVault(opCtx, vaultName, false))
}

func (e *Engine) clearVault(ctx context.Context, vaultName string, remove bool) error {
	mu := e.getVaultMutex(vaultName)
	mu.Lock()
	defer mu.Unlock()
	if !remove && e.jobManager != nil && e.jobManager.HasActiveJobUsing(vaultName, nil) {
		return ErrVaultJobActive
	}

	ws, registered, err := e.store.ResolveVault(vaultName)
	if err != nil {
		return err
	}
	if !registered {
		return fmt.Errorf("vault %q: %w", vaultName, ErrVaultNotFound)
	}
	finish, err := e.beginVaultClear(ctx, vaultName, ws, clearAllData)
	if err != nil {
		return err
	}
	defer finish()

	var retiredPrincipals []string
	if remove {
		retiredPrincipals, err = e.retireVault(ctx, ws, vaultName, "")
	} else {
		_, err = e.store.ClearVault(ctx, ws)
	}
	if err != nil {
		return fmt.Errorf("clear vault %q: %w", vaultName, err)
	}
	if remove && e.authStore != nil {
		e.authStore.NotifyPrincipalsRevoked(retiredPrincipals, "vault_retired")
	}

	e.evictVault(vaultName, ws)
	if remove {
		e.vaultMu.Delete(vaultName)
	} else if e.semantic != nil {
		if err := e.semantic.initializeSpace(ctx, vaultName, ws); err != nil {
			return err
		}
		e.semantic.wake(vaultName)
	}
	return nil
}

type clearScope uint8

const (
	clearAllData clearScope = iota
	clearEmbeddings
)

func (e *Engine) beginVaultClear(ctx context.Context, vaultName string, ws [8]byte, scope clearScope) (func(), error) {
	releases := make([]func(), 0, len(e.retroProcessors)+2)
	finish := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	abort := func(err error) (func(), error) {
		finish()
		if errors.Is(err, context.Canceled) && e.stopCtx != nil && e.stopCtx.Err() != nil {
			return nil, fmt.Errorf("engine is shutting down: %w", err)
		}
		return nil, err
	}
	for _, processor := range e.retroProcessors {
		if processor == nil || scope == clearEmbeddings && processor.Mode() != "embed" {
			continue
		}
		release, err := processor.BeginVaultClear(ctx, ws)
		if err != nil {
			return abort(fmt.Errorf("clear vault %q: wait for retroactive processor: %w", vaultName, err))
		}
		releases = append(releases, release)
	}
	if err := ctx.Err(); err != nil {
		return abort(err)
	}
	if scope == clearAllData && e.ftsWorker != nil {
		if err := e.ftsWorker.FlushVault(ctx, ws); err != nil {
			return abort(fmt.Errorf("clear vault %q: wait for keyword index: %w", vaultName, err))
		}
	}
	if e.hnswRegistry != nil {
		e.hnswRegistry.BeginClear(ws)
		releases = append(releases, func() { e.hnswRegistry.EndClear(ws) })
	}
	if scope == clearAllData {
		e.dropLabelPartition(ws)
	}
	return finish, nil
}

func (e *Engine) evictVault(vaultName string, ws [8]byte) {
	e.declaredScanCache.Delete(ws)
	if e.semantic != nil {
		v := e.semantic.vault(ws)
		v.revision.Add(1)
		v.sampleRev.Add(1)
		v.probes.Clear()
		v.unavailable.Store(false)
	}
	// The vault's recent-write vectors and guard go with its data (COG-36).
	// Runs inside the processors' clear boundary, so no embed hook can
	// re-insert a pre-clear vector after this.
	e.resetTwinVault(ws)
	if e.fts != nil {
		e.fts.InvalidateVault(ws)
	}
	e.invalidateKeywordCoverage(ws)
	if e.activation != nil {
		e.activation.ResetLog(wsVaultID(ws))
	}
	if e.noveltyDet != nil {
		e.noveltyDet.PurgeVault(binary.BigEndian.Uint32(ws[:4]))
	}
	if e.coherence != nil {
		e.coherence.DeleteVault(vaultName)
	}
	if e.activity != nil {
		e.activity.Evict(ws)
	}
}

// ErrVaultJobActive is returned by DeleteVault when a clone or merge job is
// currently running against the target vault.
var ErrVaultJobActive = fmt.Errorf("vault has an active clone/merge job in progress")

// DeleteVault removes all memories and the vault name registration.
// Returns ErrVaultJobActive if any clone/merge job is currently running against this vault.
func (e *Engine) DeleteVault(ctx context.Context, vaultName string) error {
	if err := e.refuseWrite(ctx); err != nil {
		return err
	}
	if !e.beginVaultOp() {
		return fmt.Errorf("engine is shutting down")
	}
	defer e.endVaultOp()

	opCtx, stop := e.vaultOpContext(ctx)
	defer stop()

	release, err := e.reserveVaultDeletion(opCtx, vaultName, nil)
	if err != nil {
		return err
	}
	defer release()
	return e.clearVault(opCtx, vaultName, true)
}

func (e *Engine) reserveVaultDeletion(ctx context.Context, name string, merging *vaultjob.Job) (func(), error) {
	release := e.vaults.TryReserve(name)
	if release == nil && merging != nil {
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		retry := time.NewTicker(10 * time.Millisecond)
		defer retry.Stop()
		for release == nil {
			select {
			case <-wait.Done():
				return nil, fmt.Errorf("reserve merge source %q: %w: %w", name, auth.ErrVaultBusy, wait.Err())
			case <-retry.C:
				release = e.vaults.TryReserve(name)
			}
		}
	}
	if release == nil {
		return nil, auth.ErrVaultBusy
	}
	if e.jobManager != nil && e.jobManager.HasActiveJobUsing(name, merging) {
		release()
		return nil, fmt.Errorf("delete vault %q: %w", name, ErrVaultJobActive)
	}
	return release, nil
}

func (e *Engine) beginRegisteredVault(name string) ([8]byte, func(), error) {
	ws, release, err := e.vaults.Begin(name)
	if err != nil {
		return [8]byte{}, nil, err
	}
	if err := e.ensureVaultRegistered(name, ws); err != nil {
		release()
		return [8]byte{}, nil, err
	}
	return ws, release, nil
}

func (e *Engine) ensureVaultRegistered(name string, ws [8]byte) error {
	if e.store.VaultNameExists(name) {
		return nil
	}
	configured, err := e.authStore.HasVaultConfig(name)
	if err != nil {
		return err
	}
	if !configured {
		return fmt.Errorf("vault %q: %w", name, ErrVaultNotFound)
	}
	return e.store.WriteVaultName(ws, name)
}

func (e *Engine) RegisterVaultName(name string) error {
	// Cluster single-writer gate (#596).
	if err := e.refuseNonLeaderWrite(); err != nil {
		return err
	}
	ws, release, err := e.vaults.Begin(name)
	if err != nil {
		return err
	}
	defer release()
	err = e.store.WriteVaultName(ws, name)
	if err == nil && e.semantic != nil {
		if err := e.semantic.initializeSpace(e.stopCtx, name, ws); err != nil {
			return err
		}
		e.semantic.wake(name)
	}
	return err
}

// VaultNameExists reports whether a vault with the given name is registered.
// Delegates to PebbleStore.VaultNameExists (0x0F name→prefix index lookup).
func (e *Engine) VaultNameExists(name string) bool {
	return e.store.VaultNameExists(name)
}

// RenameVault atomically renames a vault. This is a metadata-only operation —
// no engram data is moved or modified. Returns ErrVaultNotFound if oldName
// doesn't exist, ErrVaultJobActive if a clone/merge job targets the vault,
// or an error if newName already exists.
func (e *Engine) RenameVault(ctx context.Context, oldName, newName string) error {
	if err := e.refuseWrite(ctx); err != nil {
		return err
	}
	if !e.beginVaultOp() {
		return fmt.Errorf("engine is shutting down")
	}
	defer e.endVaultOp()

	release := e.vaults.TryReserve(oldName, newName)
	if release == nil {
		return auth.ErrVaultBusy
	}
	defer release()

	ws, registered, err := e.store.ResolveVault(oldName)
	if err != nil {
		return err
	}
	if !registered {
		return fmt.Errorf("vault %q: %w", oldName, ErrVaultNotFound)
	}
	if e.jobManager != nil && e.jobManager.HasActiveJobUsing(oldName, nil) {
		return fmt.Errorf("rename vault %q: %w", oldName, ErrVaultJobActive)
	}
	inUse, err := e.authStore.VaultNameInUse(newName)
	if err != nil {
		return err
	}
	if inUse {
		return fmt.Errorf("vault %q: %w", newName, ErrVaultNameCollision)
	}
	var retiredPrincipals []string
	retiredPrincipals, err = e.retireVault(ctx, ws, oldName, newName)
	if err != nil {
		return fmt.Errorf("rename vault storage: %w", err)
	}
	if e.authStore != nil {
		e.authStore.NotifyPrincipalsRevoked(retiredPrincipals, "vault_retired")
	}

	newWS := e.store.ResolveVaultPrefix(newName)
	e.declaredScanCache.Delete(ws)
	e.declaredScanCache.Delete(newWS)
	if e.hnswRegistry != nil && newWS != ws {
		e.hnswRegistry.ResetVault(ws)
	}

	// Coherence: move counters.
	if e.coherence != nil {
		e.coherence.RenameVault(oldName, newName)
	}

	// Per-vault mutex: move entry from old to new name.
	if mu, ok := e.vaultMu.LoadAndDelete(oldName); ok {
		e.vaultMu.Store(newName, mu)
	}
	if e.semantic != nil {
		e.semantic.wake(newName)
	}

	return nil
}

func (e *Engine) CreateWorkflowVault(ctx context.Context, name, label string, now, expiry time.Time) (string, auth.Capability, error) {
	if err := e.refuseWrite(ctx); err != nil {
		return "", auth.Capability{}, err
	}
	if e.authStore == nil {
		return "", auth.Capability{}, errors.New("auth store not configured")
	}
	if !e.beginVaultOp() {
		return "", auth.Capability{}, errors.New("engine is shutting down")
	}
	defer e.endVaultOp()
	registry, _ := e.store.(auth.WorkflowVaultRegistry)
	return e.authStore.CreateWorkflowVault(registry, name, label, now, expiry)
}

func (e *Engine) reclaimWorkflowVault(ctx context.Context, name string, now time.Time) error {
	if err := e.refuseWrite(ctx); err != nil {
		return err
	}
	if !e.beginVaultOp() {
		return errors.New("engine is shutting down")
	}
	defer e.endVaultOp()
	ws := e.store.VaultPrefix(name)
	registry, _ := e.store.(auth.WorkflowVaultRegistry)
	_, err := e.authStore.ReclaimWorkflowVault(registry, name, now, func() (func(), error) {
		if e.jobManager != nil && e.jobManager.HasActiveJobUsing(name, nil) {
			return nil, ErrVaultJobActive
		}
		clearCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		finish, err := e.beginVaultClear(clearCtx, name, ws, clearAllData)
		if err != nil {
			return nil, err
		}
		return func() {
			defer finish()
			e.evictVault(name, ws)
			e.vaultMu.Delete(name)
		}, nil
	})
	if errors.Is(err, ErrVaultJobActive) {
		return nil
	}
	return err
}

func (e *Engine) retireVault(ctx context.Context, ws [8]byte, name, next string) ([]string, error) {
	if native, ok := e.store.(interface {
		RetireVault(context.Context, string, string) ([][]byte, error)
	}); ok {
		hashes, err := native.RetireVault(ctx, name, next)
		var principals []string
		for _, hash := range hashes {
			principals = append(principals, auth.CapabilityPrincipal(hash))
		}
		return principals, err
	}
	legacy := e.store.(interface {
		DeleteVault(context.Context, [8]byte, string, storage.VaultRetirement) (int64, error)
		RenameVaultWithConfig([8]byte, string, string, storage.VaultRetirement) error
	})
	var principals []string
	retire := func(batch *pebble.Batch, name, next string) error {
		var err error
		principals, err = e.authStore.QueueVaultRetirementCollect(batch, name, next)
		return err
	}
	if next != "" {
		err := legacy.RenameVaultWithConfig(ws, name, next, retire)
		return principals, err
	}
	_, err := legacy.DeleteVault(ctx, ws, name, retire)
	return principals, err
}
