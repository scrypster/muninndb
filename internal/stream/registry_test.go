package stream

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestRegistry_SealAndCancel200StreamsUnder10ms(t *testing.T) {
	reg := NewRegistry(DefaultConfig())
	const n = 200
	handles := make([]*Handle, n)
	for i := range n {
		h, err := reg.Register(context.Background(), StreamMeta{
			Kind:      KindMCPSSE,
			SessionID: "s",
			Vault:     "default",
		})
		if err != nil {
			t.Fatalf("Register %d: %v", i, err)
		}
		handles[i] = h
	}
	if got := reg.ActiveCount(); got != n {
		t.Fatalf("ActiveCount = %d, want %d", got, n)
	}

	start := time.Now()
	cancelled := reg.SealAndCancel("shutdown")
	elapsed := time.Since(start)
	if cancelled != n {
		t.Fatalf("cancelled = %d, want %d", cancelled, n)
	}
	if elapsed > 10*time.Millisecond {
		t.Fatalf("SealAndCancel took %v, want <= 10ms", elapsed)
	}

	for i, h := range handles {
		select {
		case <-h.Context().Done():
		default:
			t.Fatalf("handle %d context not cancelled", i)
		}
		if h.CloseReason() != "shutdown" {
			t.Fatalf("handle %d reason = %q, want shutdown", i, h.CloseReason())
		}
		h.Close()
	}

	if _, err := reg.Register(context.Background(), StreamMeta{Kind: KindMCPSSE}); !errors.Is(err, ErrRegistrySealed) {
		t.Fatalf("Register after seal = %v, want ErrRegistrySealed", err)
	}
}

func TestRegistry_ReserveCapsAndWakeup(t *testing.T) {
	reg := NewRegistry(Config{
		SessionMaxItems: 2,
		SessionMaxBytes: 1024,
		GlobalMaxBytes:  1500,
		ReserveWait:     80 * time.Millisecond,
		RetryAfter:      2 * time.Second,
	})
	h1, err := reg.Register(context.Background(), StreamMeta{Kind: KindMCPSSE})
	if err != nil {
		t.Fatal(err)
	}
	defer h1.Close()

	p1, err := h1.Reserve(context.Background(), 500)
	if err != nil {
		t.Fatalf("Reserve 1: %v", err)
	}
	p2, err := h1.Reserve(context.Background(), 500)
	if err != nil {
		t.Fatalf("Reserve 2: %v", err)
	}

	_, err = h1.Reserve(context.Background(), 10)
	var overload *OverloadError
	if !errors.As(err, &overload) || !errors.Is(err, ErrOverloaded) {
		t.Fatalf("Reserve 3 = %v, want OverloadError", err)
	}
	if overload.RetryAfterSeconds() != 2 {
		t.Fatalf("RetryAfterSeconds = %d, want 2", overload.RetryAfterSeconds())
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(15 * time.Millisecond)
		p1.Release()
	}()
	p3, err := h1.Reserve(context.Background(), 400)
	if err != nil {
		t.Fatalf("Reserve after release should succeed: %v", err)
	}
	wg.Wait()

	h2, err := reg.Register(context.Background(), StreamMeta{Kind: KindMCPSSE})
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()

	_, err = h2.Reserve(context.Background(), 700)
	if !errors.Is(err, ErrOverloaded) {
		t.Fatalf("global cap Reserve = %v, want ErrOverloaded", err)
	}

	p2.Release()
	p3.Release()
	if got := reg.GlobalReservedBytes(); got != 0 {
		t.Fatalf("GlobalReservedBytes = %d, want 0", got)
	}
}

func TestRegistry_AuthRevocationAndPrincipalCancel(t *testing.T) {
	reg := NewRegistry(DefaultConfig())
	revoked := false
	h1, err := reg.Register(context.Background(), StreamMeta{
		Kind:         KindUIEvents,
		PrincipalKey: "session-a",
		AuthCheck: func() error {
			if revoked {
				return errors.New("revoked")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h1.Close()

	if err := h1.CheckAuth(); err != nil {
		t.Fatalf("CheckAuth before revocation: %v", err)
	}
	revoked = true
	if err := h1.CheckAuth(); !errors.Is(err, ErrAuthRevoked) {
		t.Fatalf("CheckAuth after revocation = %v, want ErrAuthRevoked", err)
	}
	select {
	case <-h1.Context().Done():
	default:
		t.Fatal("handle context not cancelled after failed CheckAuth")
	}

	h2, _ := reg.Register(context.Background(), StreamMeta{Kind: KindUIEvents, PrincipalKey: "session-b"})
	h3, _ := reg.Register(context.Background(), StreamMeta{Kind: KindUIEvents, PrincipalKey: "session-c"})
	defer h2.Close()
	defer h3.Close()

	if n := reg.CancelByPrincipal("session-b", "logout"); n != 1 {
		t.Fatalf("CancelByPrincipal = %d, want 1", n)
	}
	select {
	case <-h2.Context().Done():
	default:
		t.Fatal("h2 not cancelled on logout")
	}
	select {
	case <-h3.Context().Done():
		t.Fatal("h3 should not be cancelled")
	default:
	}

	h4, err := reg.Register(context.Background(), StreamMeta{Kind: KindRESTClusterEvents, PrincipalKey: "session-window"})
	if err != nil {
		t.Fatal(err)
	}
	defer h4.Close()

	paused := make(chan struct{})
	release := make(chan struct{})
	restore := SetCancelByPrincipalBeforeCancelHookForTesting(func(principalKey, reason string) {
		if principalKey == "session-window" && reason == "logout" {
			close(paused)
			<-release
		}
	})
	defer restore()

	cancelDone := make(chan int, 1)
	go func() {
		cancelDone <- reg.CancelByPrincipal("session-window", "logout")
	}()

	select {
	case <-paused:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("CancelByPrincipal did not reach before-cancel hook")
	}

	checkErr := h4.CheckAuth()
	if !errors.Is(checkErr, ErrAuthRevoked) {
		close(release)
		t.Fatalf("CheckAuth during unlock-to-cancel window = %v, want ErrAuthRevoked", checkErr)
	}
	var revTyped *AuthRevokedError
	if !errors.As(checkErr, &revTyped) || revTyped.Reason != "logout" {
		close(release)
		t.Fatalf("CheckAuth during unlock-to-cancel window = %#v, want AuthRevokedError{Reason: logout}", checkErr)
	}
	if _, resErr := h4.Reserve(context.Background(), 64); !errors.Is(resErr, ErrAuthRevoked) {
		close(release)
		t.Fatalf("Reserve during unlock-to-cancel window = %v, want ErrAuthRevoked", resErr)
	}

	close(release)
	if n := <-cancelDone; n != 1 {
		t.Fatalf("CancelByPrincipal = %d, want 1", n)
	}
}
