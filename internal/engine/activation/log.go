package activation

import (
	"sort"
	"sync"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

const vaultLogCap = 1000 // per-vault ring buffer capacity

// vaultLog is a per-vault ring buffer of activation events.
type vaultLog struct {
	mu      sync.RWMutex
	entries []LogEntry
	head    int
}

// ActivationLog holds independent ring buffers per vault.
// This eliminates inter-vault pollution and removes the O(200) linear scan
// that degraded Hebbian boost from +45% at 15k to +3% at 20k memories.
type ActivationLog struct {
	vaults sync.Map // uint32 → *vaultLog
}

// LogEntry records one activation event.
type LogEntry struct {
	VaultID   uint32
	At        time.Time
	EngramIDs []storage.ULID
	Scores    []float64
}

func (l *ActivationLog) getOrCreate(vaultID uint32) *vaultLog {
	if existing, ok := l.vaults.Load(vaultID); ok {
		return existing.(*vaultLog)
	}
	v, _ := l.vaults.LoadOrStore(vaultID, &vaultLog{})
	return v.(*vaultLog)
}

func (l *ActivationLog) ResetVault(vaultID uint32) {
	l.vaults.Delete(vaultID)
}

// Record appends a new activation event to the vault-scoped ring buffer.
func (l *ActivationLog) Record(entry LogEntry) {
	l.getOrCreate(entry.VaultID).record(entry)
}

func (vl *vaultLog) record(entry LogEntry) {
	vl.mu.Lock()
	defer vl.mu.Unlock()
	if len(vl.entries) < vaultLogCap {
		vl.entries = append(vl.entries, entry)
	} else {
		vl.entries[vl.head] = entry
	}
	vl.head = (vl.head + 1) % vaultLogCap
}

// Recent returns the last n entries across all vaults, newest first.
// Used for monitoring/debugging. For Hebbian scoring use RecentForVault.
func (l *ActivationLog) Recent(n int) []LogEntry {
	var all []LogEntry
	l.vaults.Range(func(_, v any) bool {
		vl := v.(*vaultLog)
		vl.mu.RLock()
		pos := (vl.head - 1 + vaultLogCap) % vaultLogCap
		for i := 0; i < len(vl.entries); i++ {
			all = append(all, vl.entries[pos])
			pos = (pos - 1 + vaultLogCap) % vaultLogCap
		}
		vl.mu.RUnlock()
		return true
	})
	sort.Slice(all, func(i, j int) bool {
		return all[i].At.After(all[j].At)
	})
	if len(all) > n {
		all = all[:n]
	}
	return all
}

// RecentForVault returns the last n entries for the given vault, newest first.
// Direct ring walk with no inter-vault filtering — O(n) on vault's own ring only.
func (l *ActivationLog) RecentForVault(vaultID uint32, n int) []LogEntry {
	v, ok := l.vaults.Load(vaultID)
	if !ok {
		return nil
	}
	vl := v.(*vaultLog)
	vl.mu.RLock()
	defer vl.mu.RUnlock()
	result := make([]LogEntry, 0, n)
	pos := (vl.head - 1 + vaultLogCap) % vaultLogCap
	for i := 0; i < len(vl.entries) && len(result) < n; i++ {
		result = append(result, vl.entries[pos])
		pos = (pos - 1 + vaultLogCap) % vaultLogCap
	}
	return result
}
