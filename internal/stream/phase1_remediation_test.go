package stream

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestHandleClose_ReclaimsUnreleasedPermitsIdempotently(t *testing.T) {
	reg := NewRegistry(Config{
		SessionMaxItems: 256,
		SessionMaxBytes: 1 << 20,
		GlobalMaxBytes:  1 << 20,
		ReserveWait:     20 * time.Millisecond,
	})
	h, err := reg.Register(context.Background(), StreamMeta{Kind: KindMCPSSE})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	const count = 200
	permits := make([]*Permit, 0, count)
	for range count {
		p, err := h.Reserve(context.Background(), 512)
		if err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		permits = append(permits, p)
	}
	if got := reg.GlobalReservedBytes(); got != count*512 {
		t.Fatalf("GlobalReservedBytes before Close = %d, want %d", got, count*512)
	}

	h.Close()
	if got := reg.GlobalReservedBytes(); got != 0 {
		t.Fatalf("GlobalReservedBytes after Close = %d, want 0 (permits leaked)", got)
	}

	for _, p := range permits {
		p.Release()
	}
	if got := reg.GlobalReservedBytes(); got != 0 {
		t.Fatalf("GlobalReservedBytes after late Release = %d, want 0", got)
	}

	h2, err := reg.Register(context.Background(), StreamMeta{Kind: KindMCPSSE})
	if err != nil {
		t.Fatalf("Register h2: %v", err)
	}
	defer h2.Close()
	p2, err := h2.Reserve(context.Background(), 1<<20)
	if err != nil {
		t.Fatalf("full global capacity not available after reclamation: %v", err)
	}
	p2.Release()
}

func TestPermitTryAdjust_EnforcesSessionAndGlobalCaps(t *testing.T) {
	reg := NewRegistry(Config{
		SessionMaxItems: 8,
		SessionMaxBytes: 4096,
		GlobalMaxBytes:  6144,
		ReserveWait:     20 * time.Millisecond,
	})
	h1, err := reg.Register(context.Background(), StreamMeta{Kind: KindMCPSSE})
	if err != nil {
		t.Fatalf("Register h1: %v", err)
	}
	defer h1.Close()
	h2, err := reg.Register(context.Background(), StreamMeta{Kind: KindMCPSSE})
	if err != nil {
		t.Fatalf("Register h2: %v", err)
	}
	defer h2.Close()

	p1, err := h1.Reserve(context.Background(), 512)
	if err != nil {
		t.Fatalf("Reserve p1: %v", err)
	}
	defer p1.Release()

	if err := p1.TryAdjust(5000); !errors.Is(err, ErrOverloaded) {
		t.Fatalf("TryAdjust past SessionMaxBytes = %v, want ErrOverloaded", err)
	}
	if got := reg.GlobalReservedBytes(); got != 512 {
		t.Fatalf("GlobalReservedBytes changed after rejected session-cap TryAdjust: %d", got)
	}

	p2, err := h2.Reserve(context.Background(), 4096)
	if err != nil {
		t.Fatalf("Reserve p2: %v", err)
	}
	defer p2.Release()

	if err := p1.TryAdjust(3000); !errors.Is(err, ErrOverloaded) {
		t.Fatalf("TryAdjust past GlobalMaxBytes = %v, want ErrOverloaded", err)
	}
	if got := reg.GlobalReservedBytes(); got != 512+4096 {
		t.Fatalf("GlobalReservedBytes breached cap: %d > %d", got, 6144)
	}

	if err := p1.TryAdjust(2048); err != nil {
		t.Fatalf("TryAdjust within both caps failed: %v", err)
	}
	if got := reg.GlobalReservedBytes(); got != 2048+4096 {
		t.Fatalf("GlobalReservedBytes = %d, want %d", got, 2048+4096)
	}
}

func TestHandleReserve_PostWaitAuthRecheckRejectsRevokedPrincipal(t *testing.T) {
	reg := NewRegistry(Config{
		SessionMaxItems: 1,
		SessionMaxBytes: 4096,
		GlobalMaxBytes:  4096,
		ReserveWait:     time.Second,
	})
	var revoked atomic.Bool
	h, err := reg.Register(context.Background(), StreamMeta{
		Kind:         KindMCPSSE,
		PrincipalKey: "key:revoked-while-waiting",
		AuthCheck: func() error {
			if revoked.Load() {
				return errors.New("revoked")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer h.Close()

	p1, err := h.Reserve(context.Background(), 256)
	if err != nil {
		t.Fatalf("Reserve p1: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		p2, err := h.Reserve(context.Background(), 256)
		if p2 != nil {
			p2.Release()
		}
		errCh <- err
	}()

	time.Sleep(30 * time.Millisecond)
	revoked.Store(true)
	p1.Release()

	select {
	case err := <-errCh:
		if !errors.Is(err, ErrAuthRevoked) {
			t.Fatalf("waiting Reserve after mid-wait revocation = %v, want ErrAuthRevoked", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiting Reserve did not wake up")
	}
	if got := reg.GlobalReservedBytes(); got != 0 {
		t.Fatalf("GlobalReservedBytes after rejected post-wait reserve = %d, want 0", got)
	}
}

func TestRegistryRegister_PostRegistrationAuthRecheckClosesOnRevokedCredential(t *testing.T) {
	reg := NewRegistry(DefaultConfig())
	h, err := reg.Register(context.Background(), StreamMeta{
		Kind:         KindMCPSSE,
		PrincipalKey: "key:already-revoked",
		AuthCheck: func() error {
			return errors.New("revoked before registration")
		},
	})
	if !errors.Is(err, ErrAuthRevoked) {
		t.Fatalf("Register with failing AuthCheck = (%v, %v), want ErrAuthRevoked", h, err)
	}
	if h != nil {
		t.Fatalf("Register returned non-nil handle on auth failure")
	}
	if got := reg.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount after rejected Register = %d, want 0", got)
	}
}
