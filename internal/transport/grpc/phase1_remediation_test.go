package grpc_test

import (
	"context"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/stream"
	transportgrpc "github.com/scrypster/muninndb/internal/transport/grpc"
	pb "github.com/scrypster/muninndb/proto/gen/go/muninn/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestGRPCSubscribe_ImmediateRevocationOnAPIKeyRevoke(t *testing.T) {
	reg := stream.NewRegistry(stream.DefaultConfig())
	ps := newPushServer(t, func(srv *transportgrpc.Server) {
		srv.SetStreamRegistry(reg)
	})
	if err := ps.store.SetVaultConfig(auth.VaultConfig{Name: "default", Public: false}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}
	token, key, err := ps.store.GenerateAPIKey("default", "grpc-stream-key", auth.ModeFull, nil)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}

	conn, err := grpc.NewClient(ps.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close()

	client := pb.NewMuninnDBClient(conn)
	ctx, cancel := context.WithTimeout(metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+token)), 5*time.Second)
	defer cancel()

	sub, err := client.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := sub.Send(&pb.SubscribeRequest{Vault: "default"}); err != nil {
		t.Fatalf("Subscribe Send: %v", err)
	}
	if _, err := sub.Recv(); err != nil {
		t.Fatalf("initial Subscribe ack Recv: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for reg.ActiveCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reg.ActiveCount() == 0 {
		t.Fatal("gRPC subscribe stream never registered")
	}

	errCh := make(chan error, 1)
	go func() {
		_, recvErr := sub.Recv()
		errCh <- recvErr
	}()

	start := time.Now()
	if err := ps.store.RevokeAPIKey("default", key.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}

	select {
	case recvErr := <-errCh:
		elapsed := time.Since(start)
		if elapsed > 500*time.Millisecond {
			t.Fatalf("gRPC stream revocation took %v, expected immediate (<500ms)", elapsed)
		}
		if st := status.Code(recvErr); st != codes.Unauthenticated {
			t.Fatalf("Recv error code = %v (%v), want Unauthenticated", st, recvErr)
		}
	case <-time.After(time.Second):
		t.Fatal("idle gRPC Subscribe stream did not terminate promptly upon RevokeAPIKey")
	}
}
