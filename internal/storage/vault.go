package storage

import (
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

var ErrVaultNameCollision = errors.New("vault name already exists")

type vaultIndex struct {
	prefix     [8]byte
	registered bool
}

func (ps *PebbleStore) vaultIndex(name string) (vaultIndex, error) {
	hash := keys.VaultPrefix(name)
	if idx, ok := ps.vaultPrefixCache.Get(hash); ok {
		return idx, nil
	}
	tok := ps.cache.guard.token()
	data, err := Get(ps.db, keys.VaultNameIndexKey(name))
	if err != nil {
		return vaultIndex{}, err
	}
	idx := vaultIndex{prefix: hash}
	if data != nil {
		if len(data) != len(hash) {
			return vaultIndex{}, fmt.Errorf("invalid vault index for %q", name)
		}
		idx = vaultIndex{prefix: [8]byte(data), registered: true}
	}
	if ps.cache.guard.vaultClean(tok) {
		ps.vaultPrefixCache.Add(hash, idx)
		if !ps.cache.guard.vaultClean(tok) {
			ps.vaultPrefixCache.Remove(hash)
		}
	}
	return idx, nil
}

func (ps *PebbleStore) vaultOwner(ws [8]byte) (string, error) {
	if owner, ok := ps.vaultOwners.Get(ws); ok {
		return owner, nil
	}
	tok := ps.cache.guard.token()
	data, err := Get(ps.db, keys.VaultMetaKey(ws))
	if err != nil {
		return "", err
	}
	owner := string(data)
	if ps.cache.guard.vaultClean(tok) {
		ps.vaultOwners.Add(ws, owner)
		if !ps.cache.guard.vaultClean(tok) {
			ps.vaultOwners.Remove(ws)
		}
	}
	return owner, nil
}

func (ps *PebbleStore) ResolveVaultPrefix(name string) [8]byte {
	if name == "" {
		name = "default"
	}
	idx, err := ps.vaultIndex(name)
	if err != nil {
		return keys.VaultPrefix(name)
	}
	return idx.prefix
}

func (ps *PebbleStore) ResolveVault(name string) ([8]byte, bool, error) {
	idx, err := ps.vaultIndex(name)
	if err != nil {
		return [8]byte{}, false, err
	}
	owner, err := ps.vaultOwner(idx.prefix)
	if err != nil {
		return [8]byte{}, false, err
	}
	if owner != name && (owner != "" || idx.registered) {
		return [8]byte{}, false, ErrVaultNameCollision
	}
	return idx.prefix, idx.registered, nil
}

func (ps *PebbleStore) WriteVaultName(ws [8]byte, name string) error {
	return ps.CommitVaultRegistration(ws, name, nil)
}

func (ps *PebbleStore) CommitVaultRegistration(ws [8]byte, name string, batch *pebble.Batch) error {
	idx, err := ps.vaultIndex(name)
	if err != nil {
		return err
	}
	if idx.registered && idx.prefix != ws {
		return ErrVaultNameCollision
	}
	owner, err := ps.vaultOwner(ws)
	if err != nil {
		return err
	}
	if owner != "" && owner != name {
		return ErrVaultNameCollision
	}
	if idx.registered && owner == name {
		if batch == nil {
			return nil
		}
		return ps.commitVaultBatch(batch)
	}
	return ps.registerVaultName(ws, name, batch)
}

func (ps *PebbleStore) registerVaultName(ws [8]byte, name string, batch *pebble.Batch) error {
	if batch == nil {
		registration := ps.db.NewBatch()
		defer registration.Close()
		batch = registration
	}
	if err := queueVaultName(batch, ws, name); err != nil {
		return err
	}
	return ps.commitVaultBatch(batch)
}

func queueVaultName(batch *pebble.Batch, ws [8]byte, name string) error {
	if err := batch.Set(keys.VaultMetaKey(ws), []byte(name), nil); err != nil {
		return err
	}
	return batch.Set(keys.VaultNameIndexKey(name), ws[:], nil)
}

func (ps *PebbleStore) commitVaultBatch(batch *pebble.Batch) error {
	if err := ps.commitBatch(batch, pebble.Sync); err != nil {
		return err
	}
	ps.replicateBatch(batch)
	return nil
}

// BackfillVaultNames scans all 0x01 engram keys, finds vault prefixes that have
// no 0x0E meta key, and writes a placeholder name for each. Called once on startup
// so that legacy data (written before vault-name persistence) is discoverable.
func (ps *PebbleStore) BackfillVaultNames() error {
	// Collect unique vault prefixes from 0x01 keys.
	seen := make(map[[8]byte]struct{})
	iter, err := ps.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{prefix.Engram},
		UpperBound: []byte{prefix.Meta},
	})
	if err != nil {
		return err
	}
	for valid := iter.First(); valid; valid = iter.Next() {
		k := iter.Key()
		if len(k) >= 25 {
			var ws [8]byte
			copy(ws[:], k[1:9])
			seen[ws] = struct{}{}
		}
	}
	iter.Close()

	// For each vault prefix, ensure both 0x0E (name) and 0x0F (forward index) are written.
	for ws := range seen {
		metaKey := keys.VaultMetaKey(ws)
		var name string

		// Determine the name (existing or new placeholder).
		val, closer, getErr := ps.db.Get(metaKey)
		if getErr == nil {
			name = string(val)
			closer.Close()
		} else {
			name = fmt.Sprintf("vault-%x", ws[:4]) // 4-byte abbreviation
		}

		// Check if forward index key exists.
		idxKey := keys.VaultNameIndexKey(name)
		_, idxCloser, idxErr := ps.db.Get(idxKey)
		if idxErr == nil {
			idxCloser.Close()
			continue // both keys already exist
		}

		// Write whichever keys are missing.
		batch := ps.db.NewBatch()
		if getErr != nil {
			batch.Set(metaKey, []byte(name), nil)
		}
		batch.Set(idxKey, ws[:], nil)
		if commitErr := ps.commitBatch(batch, nil); commitErr != nil {
			batch.Close()
			return commitErr
		}
		batch.Close()
	}
	return nil
}

// VaultNameExists returns true if a vault with the given name is registered
// (i.e. a 0x0F index key exists for the name).
func (ps *PebbleStore) VaultNameExists(name string) bool {
	idxKey := keys.VaultNameIndexKey(name)
	_, closer, err := ps.db.Get(idxKey)
	if err == nil {
		closer.Close()
		return true
	}
	return false
}

// RenameVault atomically renames a vault by updating the two index keys
// (0x0E prefix→name and 0x0F nameHash→prefix). No engram data changes.
// Returns an error if oldName doesn't match the stored name for ws, or if
// newName already exists (collision).
func (ps *PebbleStore) RenameVault(ws [8]byte, oldName, newName string) error {
	return ps.RenameVaultWithConfig(ws, oldName, newName, nil)
}

type VaultRetirement func(*pebble.Batch, string, string) error

func (ps *PebbleStore) RenameVaultWithConfig(ws [8]byte, oldName, newName string, retire VaultRetirement) error {
	current, registered, err := ps.ResolveVault(oldName)
	if err != nil {
		return err
	}
	if !registered || current != ws {
		return fmt.Errorf("vault prefix not found for %q", oldName)
	}
	idx, err := ps.vaultIndex(newName)
	if err != nil {
		return err
	}
	if idx.registered {
		return ErrVaultNameCollision
	}
	if idx.prefix != ws {
		owner, err := ps.vaultOwner(idx.prefix)
		if err != nil {
			return err
		}
		if owner != "" {
			return ErrVaultNameCollision
		}
	}
	batch := ps.db.NewBatch()
	defer batch.Close()
	if retire != nil {
		if err := retire(batch, oldName, newName); err != nil {
			return err
		}
	}
	if err := queueVaultName(batch, ws, newName); err != nil {
		return err
	}
	if err := batch.Delete(keys.VaultNameIndexKey(oldName), nil); err != nil {
		return err
	}
	return ps.commitVaultBatch(batch)
}

// ListVaultNames scans the 0x0E prefix and returns all known vault names.
func (ps *PebbleStore) ListVaultNames() ([]string, error) {
	iter, err := ps.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{prefix.VaultMeta},
		UpperBound: []byte{prefix.VaultNameIndex},
	})
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	var names []string
	for valid := iter.First(); valid; valid = iter.Next() {
		if len(iter.Key()) == 9 && iter.Key()[0] == prefix.VaultMeta {
			val := make([]byte, len(iter.Value()))
			copy(val, iter.Value())
			names = append(names, string(val))
		}
	}
	return names, nil
}
