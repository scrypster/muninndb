package storage

import (
	"bytes"
	"errors"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
)

func (ps *PebbleStore) vaultHasEngrams(ws [8]byte) (bool, error) {
	start := append([]byte{prefix.Engram}, ws[:]...)
	iter, err := ps.db.NewIter(nil)
	if err != nil {
		return false, err
	}
	found := iter.SeekGE(start) && bytes.HasPrefix(iter.Key(), start)
	return found, iter.Close()
}

func (ps *PebbleStore) CreateVaultIfAbsent(name string, batch *pebble.Batch) (bool, error) {
	ws := keys.VaultPrefix(name)
	lock := ps.countLock(ws)
	lock.Lock()
	defer lock.Unlock()

	meta, index := keys.VaultMetaKey(ws), keys.VaultNameIndexKey(name)
	for _, key := range [][]byte{meta, index} {
		_, closer, err := ps.db.Get(key)
		if err == nil {
			closer.Close()
			return false, nil
		}
		if !errors.Is(err, pebble.ErrNotFound) {
			return false, err
		}
	}
	if present, err := ps.vaultHasEngrams(ws); err != nil || present {
		return false, err
	}
	if err := ps.registerVaultName(ws, name, batch); err != nil {
		return false, err
	}
	return true, nil
}

func (ps *PebbleStore) DeleteVaultIfEmpty(name string, batch *pebble.Batch, beginClear func() (func(), error)) (bool, error) {
	ws := keys.VaultPrefix(name)
	lock := ps.countLock(ws)
	if !lock.TryLock() {
		return false, nil
	}
	defer lock.Unlock()

	for _, entry := range []struct{ key, value []byte }{
		{keys.VaultMetaKey(ws), []byte(name)},
		{keys.VaultNameIndexKey(name), ws[:]},
	} {
		data, closer, err := ps.db.Get(entry.key)
		if errors.Is(err, pebble.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		match := bytes.Equal(data, entry.value)
		closer.Close()
		if !match {
			return false, nil
		}
		if err := batch.Delete(entry.key, nil); err != nil {
			return false, err
		}
	}
	if present, err := ps.vaultHasEngrams(ws); err != nil || present {
		return false, err
	}
	finish, err := beginClear()
	if err != nil {
		return false, err
	}
	defer finish()

	if ps.provWork != nil {
		ps.provWork.Drain()
	}
	if ps.counterFlush != nil {
		ps.counterFlush.Delete(ws)
	}
	ps.transCache.persist.RLock()
	defer ps.transCache.persist.RUnlock()
	if err := ps.queueEmptyVaultClear(batch, ws); err != nil {
		return false, err
	}
	if err := ps.commitVaultBatch(batch); err != nil {
		return false, err
	}
	ps.vaultCounters.Delete(ws)
	ps.resetRetired(ws)
	return true, nil
}

func (ps *PebbleStore) queueEmptyVaultClear(batch *pebble.Batch, ws [8]byte) error {
	iter, err := ps.db.NewIter(nil)
	if err != nil {
		return err
	}
	defer iter.Close()
	for _, p := range clearVaultDataPrefixes {
		if p == prefix.Engram {
			continue
		}
		start := append([]byte{p}, ws[:]...)
		if p == prefix.Transition {
			if err := batch.DeleteRange(start, keys.PrefixUpperBound(start), nil); err != nil {
				return err
			}
			continue
		}
		found := iter.SeekGE(start) && bytes.HasPrefix(iter.Key(), start)
		if err := iter.Error(); err != nil {
			return err
		}
		if !found {
			continue
		}
		first := bytes.Clone(iter.Key())
		multiple := iter.Next() && bytes.HasPrefix(iter.Key(), start)
		if err := iter.Error(); err != nil {
			return err
		}
		if multiple {
			err = batch.DeleteRange(start, prefixUpperBound(start), nil)
		} else {
			err = batch.Delete(first, nil)
		}
		if err != nil {
			return err
		}
	}
	return ps.deleteVaultEntityReverseIndex(batch, ws)
}
