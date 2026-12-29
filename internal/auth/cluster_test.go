package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func newClusterTestStore(t *testing.T) *Store {
	t.Helper()
	db := v2test.New(t)
	return NewV2Store(db, policy.NewSystemClock())
}

var errTestNotLeader = errors.New("test: not the cortex")

func TestAuthStore_FollowerRefusesConfigWrites(t *testing.T) {
	s := newClusterTestStore(t)
	s.SetWriteGate(func() error { return errTestNotLeader })

	exp := time.Now().Add(time.Hour)
	cases := map[string]func() error{
		"SetVaultConfig":      func() error { return s.SetVaultConfig(VaultConfig{Name: "probe", Public: true}) },
		"DeleteVaultConfig":   func() error { return s.DeleteVaultConfig("probe") },
		"RenameVaultConfig":   func() error { return s.RenameVaultConfig("probe", "probe2") },
		"GenerateAPIKey":      func() error { _, _, err := s.GenerateAPIKey("probe", "l", ModeFull, nil); return err },
		"RevokeAPIKey":        func() error { return s.RevokeAPIKey("probe", "AAAAAAAAAAA") },
		"GenerateCapability":  func() error { _, _, err := s.GenerateCapability("probe", "l", ModeFull, "o", &exp); return err },
		"RevokeCapability":    func() error { return s.RevokeCapability("probe", "AAAAAAAAAAA") },
		"ChangeAdminPassword": func() error { return s.ChangeAdminPassword("root", "hunter2") },
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			if err := fn(); !errors.Is(err, errTestNotLeader) {
				t.Errorf("%s on a follower: err = %v, want the write gate's error — "+
					"this configuration change would be committed locally and never "+
					"replicated (#596 issue 2)", name, err)
			}
		})
	}

	// Nothing landed.
	if cfg, _ := s.GetVaultConfig("probe"); cfg.Public {
		t.Error("refused SetVaultConfig still landed: vault is Public")
	}
}

// TestAuthStore_StandaloneUnaffected: with neither seam wired (every
// non-cluster server) the store behaves exactly as before.
func TestAuthStore_StandaloneUnaffected(t *testing.T) {
	s := newClusterTestStore(t)
	if err := s.SetVaultConfig(VaultConfig{Name: "probe", Public: true}); err != nil {
		t.Fatalf("standalone SetVaultConfig: %v", err)
	}
	cfg, err := s.GetVaultConfig("probe")
	if err != nil || !cfg.Public {
		t.Fatalf("GetVaultConfig = %+v, %v; want Public", cfg, err)
	}
}
