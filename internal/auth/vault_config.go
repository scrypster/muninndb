package auth

import (
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Which unconfigured vaults have been noted in the log, so each is noted once
// (noteUnconfiguredVault). The set is bounded: see there.
var (
	warnedUnconfiguredVaults sync.Map     // name (cut to maxWarnedVaultNameBytes) -> struct{}
	warnedUnconfiguredCount  atomic.Int64 // names in the set, or reserved for it
	warnedUnconfiguredFull   atomic.Bool  // the "no more will be noted" line was written
)

const (
	// maxWarnedUnconfiguredVaults is how many distinct unconfigured vault
	// names are remembered and noted. A deployment has a handful of vaults
	// without an explicit policy. Names past this many are not an operator's
	// vaults, they are whatever callers are sending.
	maxWarnedUnconfiguredVaults = 256

	// maxWarnedVaultNameBytes is how much of a name is remembered and logged:
	// the longest a vault name may be (IsValidVaultName). A longer name cannot
	// belong to a vault; it is remembered and shown by its first bytes.
	maxWarnedVaultNameBytes = 64

	msgUnconfiguredVault      = "vault has no explicit config — defaulting to locked access (fail-closed); call SetVaultConfig to set an explicit policy"
	msgUnconfiguredVaultLimit = "more vaults with no explicit config have been asked about than are remembered; further ones are treated as locked without being noted"
)

// noteUnconfiguredVault notes in the log, once per vault and at DEBUG, that a
// vault has no explicit configuration and is being treated as locked.
//
// What it keeps is bounded, because the name comes from the caller and is
// looked up BEFORE the caller has shown a credential: a request with no key
// names a vault, on any transport, and the name comes here to find out whether
// that vault is public. Remembering every name asked about let any caller grow
// the server's memory without limit, and, while these lines were written at
// WARN, its log too: 2,000 handshakes naming distinct 32 KiB vaults left 80 MiB
// behind. So at most maxWarnedUnconfiguredVaults names are remembered, each cut
// to maxWarnedVaultNameBytes, which is at most 16 KiB and 257 lines for the
// life of the process: one per name, and one saying no more will be noted.
//
// Both lines are DEBUG. The per-vault line is, because locked is the default
// and not a fault (#938); the line saying the set is full is, because any
// caller with no key can fill the set, and a WARN that anyone can cause is not
// a signal. Nothing an operator relies on is lost when the set fills: the
// startup notice that names unconfigured vaults (UnconfiguredVaults) is built
// from the vaults the server stores, not from what callers asked about.
func noteUnconfiguredVault(vault string) {
	name := vault
	if len(name) > maxWarnedVaultNameBytes {
		name = name[:maxWarnedVaultNameBytes] + "…"
	}
	if _, seen := warnedUnconfiguredVaults.Load(name); seen {
		return
	}
	// Take a place before storing, so the set never holds more than the limit
	// however many callers arrive at once.
	if warnedUnconfiguredCount.Add(1) > maxWarnedUnconfiguredVaults {
		warnedUnconfiguredCount.Add(-1)
		if warnedUnconfiguredFull.CompareAndSwap(false, true) {
			slog.Debug(msgUnconfiguredVaultLimit, "remembered", maxWarnedUnconfiguredVaults)
		}
		return
	}
	if _, already := warnedUnconfiguredVaults.LoadOrStore(name, struct{}{}); already {
		warnedUnconfiguredCount.Add(-1)
		return
	}
	slog.Debug(msgUnconfiguredVault, "vault", name)
}

// resetUnconfiguredVaultWarnings forgets every name. Tests only.
func resetUnconfiguredVaultWarnings() {
	warnedUnconfiguredVaults.Range(func(k, _ any) bool {
		warnedUnconfiguredVaults.Delete(k)
		return true
	})
	warnedUnconfiguredCount.Store(0)
	warnedUnconfiguredFull.Store(false)
}

// unconfiguredVaultWarningsHeld reports how many names are remembered and how
// many bytes they hold. Tests only.
func unconfiguredVaultWarningsHeld() (names, bytes int) {
	warnedUnconfiguredVaults.Range(func(k, _ any) bool {
		names++
		bytes += len(k.(string))
		return true
	})
	return names, bytes
}

func (s *Store) GetVaultConfig(vault string) (VaultConfig, error) {
	record, err := s.GetVaultRecord(vault)
	if err != nil {
		return VaultConfig{}, err
	}
	if record.Public {
		if _, err := s.vaults.resolve(vault); err != nil {
			return VaultConfig{}, err
		}
	}
	return record.VaultConfig, nil
}

type VaultRecord struct {
	VaultConfig
	WorkflowExpiresAt *time.Time `json:"workflow_expires_at,omitempty"`
}

func (s *Store) GetVaultRecord(vault string) (VaultRecord, error) {
	record, found, err := s.lookupVaultRecord(vault)
	if err != nil {
		return VaultRecord{}, err
	}
	if !found {
		// Fail-closed: any vault that has never been explicitly configured
		// requires an API key. Operators should call SetVaultConfig to
		// establish an explicit policy for each vault.
		//
		// Noted once per vault per process, at DEBUG (noteUnconfiguredVault).
		// Locked is the secure default, not a fault: at WARN this printed one
		// line per unconfigured vault on every start, a permanent alarm for a
		// state that is by design. The server reports the same vaults in ONE
		// startup line (UnconfiguredVaults); a caller without a key still gets
		// the auth error at the request, which is where it is actionable.
		noteUnconfiguredVault(vault)
		return VaultRecord{VaultConfig: VaultConfig{Name: vault}}, nil
	}
	return record, nil
}

func (s *Store) lookupVaultRecord(vault string) (VaultRecord, bool, error) {
	return s.v2.config(vault)
}

// UnconfiguredVaults returns, sorted, the names in vaults that have no stored
// config: the vaults that take the fail-closed default and require an API key.
// It is what the server reports in its one-line startup notice.
func (s *Store) UnconfiguredVaults(vaults []string) ([]string, error) {
	cfgs, err := s.ListVaultConfigs()
	if err != nil {
		return nil, err
	}
	configured := make(map[string]struct{}, len(cfgs))
	for _, c := range cfgs {
		configured[c.Name] = struct{}{}
	}
	var out []string
	for _, v := range vaults {
		if _, ok := configured[v]; !ok {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *Store) SetVaultConfig(cfg VaultConfig) error {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return err
	}
	release, err := s.BeginVaultUse(cfg.Name)
	if err != nil {
		return err
	}
	defer release()
	return s.v2.putConfig(cfg, false)
}

func (s *Store) ConfigureVault(name string, edit func(*VaultConfig)) error {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return err
	}
	_, release, err := s.vaults.Begin(name)
	if err != nil {
		return err
	}
	defer release()
	cfg, err := s.GetVaultConfig(name)
	if err != nil {
		return err
	}
	edit(&cfg)
	cfg.Name = name
	return s.v2.putConfig(cfg, true)
}

func (s *Store) DeleteUnregisteredVault(name string) (bool, error) {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return false, err
	}
	release := s.vaults.TryReserve(name)
	if release == nil {
		return false, ErrVaultBusy
	}
	defer release()
	if registry := s.vaults.registry; registry != nil {
		_, registered, err := registry.ResolveVault(name)
		if err != nil || registered {
			return false, err
		}
	}
	if _, found, err := s.lookupVaultRecord(name); err != nil || !found {
		return false, err
	}
	principals, err := s.v2.retire(name, "", nil)
	if err != nil {
		return false, err
	}
	s.NotifyPrincipalsRevoked(principals, "vault_retired")
	return true, nil
}

func (s *Store) RenameVaultConfig(oldName, newName string) error {
	if gerr := s.refuseNonLeaderWrite(); gerr != nil {
		return gerr
	}
	release := s.vaults.TryReserve(oldName, newName)
	if release == nil {
		return ErrVaultBusy
	}
	defer release()
	return s.v2.renameConfig(oldName, newName)
}

func (s *Store) DeleteVaultConfig(name string) error {
	if err := s.refuseNonLeaderWrite(); err != nil {
		return err
	}
	release := s.vaults.TryReserve(name)
	if release == nil {
		return ErrVaultBusy
	}
	defer release()
	return s.v2.deleteConfig(name)
}

func (s *Store) KnownVaultNames() ([]string, error) {
	if s == nil {
		return nil, nil
	}
	return s.v2.knownVaultNames()
}

func (s *Store) ListVaultConfigs() ([]VaultConfig, error) {
	return s.v2.configs()
}
