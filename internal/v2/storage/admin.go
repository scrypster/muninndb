package storage

import (
	"bytes"
	"strings"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type PreparedPutAdminUser = mutation[encodedRow[codec.AdminUser]]
type adminName string
type PreparedDeleteAdminUser = mutation[adminName]

func PreparePutAdminUser(v codec.AdminUser) (*PreparedPutAdminUser, error) {
	return putRow(cmdDatasetAdmin, prefix.GlobalAdminUserKey(prefix.ID16{}, v.Username), v, codec.EncodeAdminUser)
}

func PrepareDeleteAdminUser(name string) (*PreparedDeleteAdminUser, error) {
	if name == "" {
		return nil, ErrInvalidRequest
	}
	if len(prefix.GlobalAdminUserKey(prefix.ID16{}, name)) > codec.MaxSingleRowBytes {
		return nil, ErrTooLarge
	}
	return newMutation(cmdDatasetAdmin, adminName(strings.Clone(name)), len(name), func(w *cmdScratch, s prefix.Scope, _ int64, n adminName) (any, error) {
		w.Delete(prefix.GlobalAdminUserKey(s.DatasetID, string(n)))
		return nil, nil
	}), nil
}

func scratchRow[T any](w *cmdScratch, k []byte, decode func([]byte) (T, error)) (T, bool, error) {
	raw, found, err := w.Get(k)
	if !found || err != nil {
		var zero T
		return zero, false, err
	}
	v, err := codec.DecodeDomainRow(k, raw, decode)
	return v, err == nil, err
}

func registration(w *cmdScratch, s prefix.Scope) (codec.VaultRegistration, error) {
	r, ok, err := scratchRow(w, prefix.GlobalVaultNameByIDKey(s.DatasetID, s.VaultID), codec.DecodeVaultRegistration)
	if err != nil {
		return r, err
	}
	if !ok {
		return r, ErrVaultNotFound
	}
	if r.IncarnationID != s.IncarnationID {
		return r, ErrIncarnationMismatch
	}
	return r, nil
}

func promoteVault(w *cmdScratch, dataset [16]byte, reg codec.VaultRegistration) error {
	if !reg.AuthOnly {
		return nil
	}
	if reg.ReservedBy != [16]byte{} {
		return ErrVaultExists
	}
	reg.AuthOnly = false
	reg.Rev++
	raw, err := codec.EncodeVaultRegistration(reg)
	if err != nil {
		return err
	}
	w.Set(prefix.GlobalVaultByNameKey(dataset, reg.Name), raw)
	w.Set(prefix.GlobalVaultNameByIDKey(dataset, reg.VaultID), raw)
	return nil
}

func PrepareRegisterVault(name string) Prepared {
	return newMutation(cmdAdmin, name, len(name), func(w *cmdScratch, s prefix.Scope, _ int64, name string) (any, error) {
		reg, err := registration(w, s)
		if err != nil {
			return nil, err
		}
		if reg.Name != name {
			return nil, ErrConflict
		}
		return nil, promoteVault(w, s.DatasetID, reg)
	})
}

type PreparedPutVaultConfig = mutation[encodedRow[codec.VaultConfig]]
type deleteConfig struct{}
type PreparedDeleteVaultConfig = mutation[deleteConfig]

func PreparePutVaultConfig(v codec.VaultConfig) (*PreparedPutVaultConfig, error) {
	row, err := freezeRow(prefix.GlobalVaultConfigKey(prefix.ID16{}, v.VaultID), v, codec.EncodeVaultConfig)
	if err != nil {
		return nil, err
	}
	return newMutation(cmdAdmin, row, row.size(), func(w *cmdScratch, s prefix.Scope, _ int64, r encodedRow[codec.VaultConfig]) (any, error) {
		reg, err := registration(w, s)
		if err != nil {
			return nil, err
		}
		cfg, err := codec.DecodeVaultConfig(r.value)
		if err != nil {
			return nil, err
		}
		if cfg.Name != reg.Name || cfg.VaultID != s.VaultID {
			return nil, ErrConflict
		}
		w.Set(r.scopedKey(s), r.value)
		return nil, nil
	}), nil
}

func PrepareDeleteVaultConfig() *PreparedDeleteVaultConfig {
	return newMutation(cmdAdmin, deleteConfig{}, 0, func(w *cmdScratch, s prefix.Scope, _ int64, _ deleteConfig) (any, error) {
		w.Delete(prefix.GlobalVaultConfigKey(s.DatasetID, s.VaultID))
		return nil, nil
	})
}

type credential interface {
	codec.APIKey | codec.Capability
}

type credentialTable[T credential] struct {
	kind, indexKind byte
	key             func(prefix.ID16, prefix.Hash32) []byte
	indexKey        func(prefix.ID16, prefix.ID16, string) []byte
	encode          func(T) ([]byte, error)
	decode          func([]byte) (T, error)
	encodeIndex     func(codec.CredentialIndex) ([]byte, error)
	decodeIndex     func([]byte) (codec.CredentialIndex, error)
}

var apiKeys = credentialTable[codec.APIKey]{
	kind:        prefix.KindGlobalAPIKey,
	indexKind:   prefix.KindGlobalAPIKeyVaultIdx,
	key:         prefix.GlobalAPIKeyKey,
	indexKey:    prefix.GlobalAPIKeyVaultIdxKey,
	encode:      codec.EncodeAPIKey,
	decode:      codec.DecodeAPIKey,
	encodeIndex: codec.EncodeAPIKeyVaultIdx,
	decodeIndex: codec.DecodeAPIKeyVaultIdx,
}
var capabilities = credentialTable[codec.Capability]{
	kind:        prefix.KindGlobalCapability,
	indexKind:   prefix.KindGlobalCapabilityVaultIdx,
	key:         prefix.GlobalCapabilityKey,
	indexKey:    prefix.GlobalCapabilityVaultIdxKey,
	encode:      codec.EncodeCapability,
	decode:      codec.DecodeCapability,
	encodeIndex: codec.EncodeCapabilityVaultIdx,
	decodeIndex: codec.DecodeCapabilityVaultIdx,
}

type PreparedPutAPIKey = mutation[encodedRow[codec.APIKey]]
type PreparedPutCapability = mutation[encodedRow[codec.Capability]]
type credentialID[T credential] string
type PreparedDeleteAPIKey = mutation[credentialID[codec.APIKey]]
type PreparedDeleteCapability = mutation[credentialID[codec.Capability]]

func PreparePutAPIKey(v codec.APIKey) (*PreparedPutAPIKey, error) { return apiKeys.prepare(v) }
func PreparePutCapability(v codec.Capability) (*PreparedPutCapability, error) {
	return capabilities.prepare(v)
}

func PrepareDeleteAPIKey(id string) (*PreparedDeleteAPIKey, error) { return apiKeys.prepareDelete(id) }
func PrepareDeleteCapability(id string) (*PreparedDeleteCapability, error) {
	return capabilities.prepareDelete(id)
}

func (t credentialTable[T]) prepare(v T) (*mutation[encodedRow[T]], error) {
	row, err := freezeRow(t.key(prefix.ID16{}, codec.APIKey(v).KeyHash), v, t.encode)
	if err != nil {
		return nil, err
	}
	return newMutation(cmdAdmin, row, row.size(), t.put), nil
}

func (t credentialTable[T]) put(w *cmdScratch, s prefix.Scope, _ int64, r encodedRow[T]) (any, error) {
	reg, err := registration(w, s)
	if err != nil {
		return nil, err
	}
	v, err := t.decode(r.value)
	if err != nil {
		return nil, err
	}
	c := codec.APIKey(v)
	if c.Vault != reg.Name {
		return nil, ErrConflict
	}
	primary := r.scopedKey(s)
	idx := t.indexKey(s.DatasetID, s.VaultID, c.ID)
	old, ok, err := scratchRow(w, primary, t.decode)
	if err != nil {
		return nil, err
	}
	if ok {
		prev := codec.APIKey(old)
		if prev.Vault != reg.Name {
			return nil, ErrConflict
		}
		if prev.ID != c.ID {
			w.Delete(t.indexKey(s.DatasetID, s.VaultID, prev.ID))
		}
	}
	prev, exists, err := scratchRow(w, idx, t.decodeIndex)
	if err != nil {
		return nil, err
	}
	if exists && prev.KeyHash != c.KeyHash {
		t.remove(w, s, prev)
	}
	raw, err := t.encodeIndex(codec.CredentialIndex{VaultID: s.VaultID, ID: c.ID, KeyHash: c.KeyHash})
	if err != nil {
		return nil, err
	}
	w.Set(primary, r.value)
	w.Set(idx, raw)
	return nil, nil
}

func (t credentialTable[T]) remove(w *cmdScratch, s prefix.Scope, idx codec.CredentialIndex) {
	w.Delete(t.key(s.DatasetID, idx.KeyHash))
	w.Delete(t.indexKey(s.DatasetID, s.VaultID, idx.ID))
	w.Delete(prefix.GlobalLegacyTruncatedVerifierKey(s.DatasetID, t.kind, idx.KeyHash))
}

func (t credentialTable[T]) prepareDelete(id string) (*mutation[credentialID[T]], error) {
	if id == "" {
		return nil, ErrInvalidRequest
	}
	if len(t.indexKey(prefix.ID16{}, prefix.ID16{}, id)) > codec.MaxSingleRowBytes {
		return nil, ErrTooLarge
	}
	return newMutation(cmdAdmin, credentialID[T](strings.Clone(id)), len(id), func(w *cmdScratch, s prefix.Scope, _ int64, id credentialID[T]) (any, error) {
		idx, ok, err := scratchRow(w, t.indexKey(s.DatasetID, s.VaultID, string(id)), t.decodeIndex)
		if err != nil || !ok {
			return nil, err
		}
		t.remove(w, s, idx)
		return nil, nil
	}), nil
}

func (t credentialTable[T]) changeVault(w *cmdScratch, s prefix.Scope, old, name string) error {
	lo := prefix.CredentialIndexPrefix(s.DatasetID, s.VaultID, t.indexKind)
	rows, err := w.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return err
	}
	for _, row := range rows {
		idx, err := codec.DecodeDomainRow(row.Key, row.Value, t.decodeIndex)
		if err != nil {
			return err
		}
		key := t.key(s.DatasetID, idx.KeyHash)
		v, ok, err := scratchRow(w, key, t.decode)
		if err != nil {
			return err
		}
		c := codec.APIKey(v)
		if !ok || c.ID != idx.ID || c.Vault != old {
			return ErrConflict
		}
		if name == "" {
			t.remove(w, s, idx)
			continue
		}
		c.Vault = name
		raw, err := t.encode(T(c))
		if err != nil {
			return err
		}
		w.Set(key, raw)
	}
	return nil
}

type renameVault struct{ from, to string }
type PreparedRenameVault = mutation[renameVault]
type deleteVault string
type PreparedDeleteVault = mutation[deleteVault]

func PrepareRenameVault(from, to string) (*PreparedRenameVault, error) {
	if !isValidVaultName(from) || !isValidVaultName(to) {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdAdmin, renameVault{strings.Clone(from), strings.Clone(to)}, len(from)+len(to), func(w *cmdScratch, s prefix.Scope, _ int64, r renameVault) (any, error) {
		return nil, changeVault(w, s, r.from, r.to)
	}), nil
}

func PrepareDeleteVault(name string) (*PreparedDeleteVault, error) {
	if !isValidVaultName(name) {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdAdmin, deleteVault(strings.Clone(name)), len(name), func(w *cmdScratch, s prefix.Scope, _ int64, n deleteVault) (any, error) {
		return nil, changeVault(w, s, string(n), "")
	}), nil
}

func PrepareDeleteEmptyVault(name string) (*PreparedDeleteVault, error) {
	if !isValidVaultName(name) {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdAdmin, deleteVault(strings.Clone(name)), len(name), func(w *cmdScratch, s prefix.Scope, _ int64, n deleteVault) (any, error) {
		stats, err := readVaultStatsScratch(w, s)
		if err != nil {
			return nil, err
		}
		if stats.Total != 0 {
			return nil, ErrConflict
		}
		return nil, changeVault(w, s, string(n), "")
	}), nil
}

func changeVault(w *cmdScratch, s prefix.Scope, from, to string) error {
	reg, err := registration(w, s)
	if err != nil {
		return err
	}
	return changeRegisteredVault(w, s, reg, from, to)
}

func changeRegisteredVault(w *cmdScratch, s prefix.Scope, reg codec.VaultRegistration, from, to string) error {
	if reg.Name != from {
		return ErrVaultNotFound
	}
	if to != "" {
		if _, found, err := w.Get(prefix.GlobalVaultByNameKey(s.DatasetID, to)); err != nil {
			return err
		} else if found {
			return ErrVaultExists
		}
	}
	if err := apiKeys.changeVault(w, s, from, to); err != nil {
		return err
	}
	if err := capabilities.changeVault(w, s, from, to); err != nil {
		return err
	}
	if _, reserved := w.vaultNames[from]; !reserved {
		w.Delete(prefix.GlobalVaultByNameKey(s.DatasetID, from))
		w.removedNames[from] = true
	}
	byID := prefix.GlobalVaultNameByIDKey(s.DatasetID, s.VaultID)
	configKey := prefix.GlobalVaultConfigKey(s.DatasetID, s.VaultID)
	if to == "" {
		if err := deleteReceiptLocators(w, s); err != nil {
			return err
		}
		w.Delete(byID)
		w.Delete(configKey)
		deletePrefix(w, append(prefix.DatasetGlobalKindRange(prefix.KindGlobalBulkStagingJob, s.DatasetID).Lower, s.VaultID[:]...))
		clearScope(w, s)
		w.newIncarnations[s.VaultID] = [16]byte{}
		return nil
	}
	cfg, ok, err := scratchRow(w, configKey, codec.DecodeVaultConfig)
	if err != nil {
		return err
	}
	if ok {
		cfg.Name = to
		cfg.WorkflowExpiresAt = nil
		raw, err := codec.EncodeVaultConfig(cfg)
		if err != nil {
			return err
		}
		w.Set(configKey, raw)
	}
	reg.Name = to
	reg.Rev++
	raw, err := codec.EncodeVaultRegistration(reg)
	if err != nil {
		return err
	}
	w.Set(byID, raw)
	w.Set(prefix.GlobalVaultByNameKey(s.DatasetID, to), raw)
	w.vaultNames[to] = s.VaultID
	return nil
}

func deleteReceiptLocators(w *cmdScratch, s prefix.Scope) error {
	r := prefix.DatasetGlobalKindRange(prefix.KindGlobalLegacyOpReceiptLocator, s.DatasetID)
	it, err := w.base.NewIter(&pebble.IterOptions{LowerBound: r.Lower, UpperBound: r.Upper})
	if err != nil {
		return err
	}
	defer it.Close()
	for it.First(); it.Valid(); it.Next() {
		vault, err := codec.DecodeImportedFields(it.Key(), it.Value())
		if err != nil {
			return err
		}
		if bytes.Equal(vault, s.VaultID[:]) {
			w.Delete(it.Key())
		}
	}
	return it.Error()
}

func PrepareCreateWorkflowVault(cfg codec.VaultConfig, capability codec.Capability, clock policy.Clock) (*PreparedCreateVault, error) {
	create, err := PrepareCreateVault(cfg.Name, clock)
	if err != nil {
		return nil, err
	}
	cfg.VaultID = create.vaultID
	config, err := PreparePutVaultConfig(cfg)
	if err != nil {
		return nil, err
	}
	cap, err := PreparePutCapability(capability)
	if err != nil {
		return nil, err
	}
	create.initial, err = PrepareBatch(config, cap)
	if err != nil {
		return nil, err
	}
	create.estBytes = addSaturatingBytes(create.estBytes, create.initial.size)
	return create, nil
}

type retirement struct {
	name, next string
	reclaim    bool
	remove     bool
	at         time.Time
}

func PrepareVaultRetirement(name, next string, remove bool, reclaimAt *time.Time) (*PreparedBatch, error) {
	if !isValidVaultName(name) || next != "" && !isValidVaultName(next) {
		return nil, ErrInvalidRequest
	}
	r := retirement{name: name, next: next, remove: remove}
	if reclaimAt != nil {
		r.reclaim = true
		r.at = *reclaimAt
	}
	return PrepareBatch(newMutation(cmdAdmin, r, len(name)+len(next), retireVault))
}

func releaseNames(w *cmdScratch, s prefix.Scope, next string) error {
	bounds := prefix.DatasetGlobalKindRange(prefix.KindGlobalVaultByName, s.DatasetID)
	rows, err := w.ScanRange(bounds.Lower, bounds.Upper)
	if err != nil {
		return err
	}
	for _, row := range rows {
		reg, err := codec.DecodeDomainRow(row.Key, row.Value, codec.DecodeVaultRegistration)
		if err != nil {
			return err
		}
		if reg.ReservedBy != s.VaultID || next != "" && reg.Name != next {
			continue
		}
		old := prefix.Scope{DatasetID: s.DatasetID, VaultID: reg.VaultID, IncarnationID: reg.IncarnationID}
		if err := changeVault(w, old, reg.Name, ""); err != nil {
			return err
		}
	}
	return nil
}

func reserveName(w *cmdScratch, s prefix.Scope, name string, now int64) error {
	reg := codec.VaultRegistration{Name: name, Rev: 1, VaultID: NewULIDAt(now), IncarnationID: NewULIDAt(now), AuthOnly: true, ReservedBy: s.VaultID}
	raw, err := codec.EncodeVaultRegistration(reg)
	if err != nil {
		return err
	}
	scope := prefix.Scope{DatasetID: s.DatasetID, VaultID: reg.VaultID, IncarnationID: reg.IncarnationID}
	w.Set(prefix.GlobalVaultNameByIDKey(s.DatasetID, reg.VaultID), raw)
	w.Set(prefix.GlobalVaultByNameKey(s.DatasetID, name), raw)
	w.vaultNames[name] = reg.VaultID
	w.newIncarnations[reg.VaultID] = reg.IncarnationID
	if err := writeVaultStatsScratch(w, scope, codec.VaultStats{FTSVersion: 1}); err != nil {
		return err
	}
	lo := prefix.CredentialIndexPrefix(s.DatasetID, s.VaultID, apiKeys.indexKind)
	rows, err := w.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return err
	}
	for _, row := range rows {
		idx, err := codec.DecodeDomainRow(row.Key, row.Value, apiKeys.decodeIndex)
		if err != nil {
			return err
		}
		idx.VaultID = reg.VaultID
		raw, err := apiKeys.encodeIndex(idx)
		if err != nil {
			return err
		}
		w.Delete(row.Key)
		w.Set(apiKeys.indexKey(s.DatasetID, reg.VaultID, idx.ID), raw)
	}
	return nil
}

func retireVault(w *cmdScratch, s prefix.Scope, now int64, r retirement) (any, error) {
	reg, err := registration(w, s)
	if err != nil {
		return nil, err
	}
	if reg.Name != r.name {
		return nil, ErrVaultNotFound
	}
	cfgKey := prefix.GlobalVaultConfigKey(s.DatasetID, s.VaultID)
	if r.reclaim {
		cfg, ok, err := scratchRow(w, cfgKey, codec.DecodeVaultConfig)
		if err != nil {
			return nil, err
		}
		if !ok || cfg.Public || cfg.WorkflowExpiresAt == nil || !r.at.After(*cfg.WorkflowExpiresAt) {
			return nil, ErrConflict
		}
		stats, err := readVaultStatsScratch(w, s)
		if err != nil {
			return nil, err
		}
		if stats.Total != 0 {
			return nil, ErrConflict
		}
		lo := prefix.CredentialIndexPrefix(s.DatasetID, s.VaultID, apiKeys.indexKind)
		rows, err := w.ScanRange(lo, prefix.PrefixUpperBound(lo))
		if err != nil {
			return nil, err
		}
		if len(rows) != 0 {
			return nil, ErrConflict
		}
	}
	lo := prefix.CredentialIndexPrefix(s.DatasetID, s.VaultID, capabilities.indexKind)
	rows, err := w.ScanRange(lo, prefix.PrefixUpperBound(lo))
	if err != nil {
		return nil, err
	}
	var hashes [][]byte
	for _, row := range rows {
		idx, err := codec.DecodeDomainRow(row.Key, row.Value, capabilities.decodeIndex)
		if err != nil {
			return nil, err
		}
		cap, ok, err := scratchRow(w, capabilities.key(s.DatasetID, idx.KeyHash), capabilities.decode)
		if err != nil {
			return nil, err
		}
		if !ok || cap.Vault != r.name || cap.ID != idx.ID {
			return nil, ErrConflict
		}
		hashes = append(hashes, cap.StorageHash)
		capabilities.remove(w, s, idx)
	}
	if r.remove || r.reclaim || r.next != "" || reg.AuthOnly {
		if reg.ReservedBy != [16]byte{} {
			return nil, ErrConflict
		}
		if err := releaseNames(w, s, r.next); err != nil {
			return nil, err
		}
		if r.next != "" {
			if err := reserveName(w, s, r.name, now); err != nil {
				return nil, err
			}
		}
		return hashes, changeRegisteredVault(w, s, reg, r.name, r.next)
	}
	w.Delete(cfgKey)
	return hashes, nil
}
