package mbp_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/engine/activation"
	"github.com/scrypster/muninndb/internal/engine/trigger"
	"github.com/scrypster/muninndb/internal/index/fts"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/stream"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/v2test"
)

func TestMBP_ImmediateRevocationWithStreamRegistry(t *testing.T) {
	reg := stream.NewRegistry(stream.DefaultConfig())
	env := newMatrixEnvWith(t, func(srv *mbp.Server) {
		srv.SetStreamRegistry(reg)
	})
	const vault = "mbp-revoke-vault"
	if err := env.store.SetVaultConfig(auth.VaultConfig{Name: vault, Public: false}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}
	token, key, err := env.store.GenerateAPIKey(vault, "mbp-idle", auth.ModeFull, nil)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}

	client := dialMBP(t, env.addr, token, vault)
	if r := client.request(mbp.TypePing, &mbp.PingRequest{Data: "alive"}); r.frameType != mbp.TypePong {
		t.Fatalf("initial PING = 0x%02X %q, want PONG", r.frameType, r.message)
	}

	start := time.Now()
	if err := env.store.RevokeAPIKey(vault, key.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}

	_ = client.conn.SetReadDeadline(time.Now().Add(time.Second))
	if f, readErr := mbp.ReadFrame(client.conn); readErr == nil {
		t.Fatalf("expected closed connection on idle revocation, got frame 0x%02X", f.Type)
	} else if ne, ok := readErr.(interface{ Timeout() bool }); ok && ne.Timeout() {
		t.Fatalf("idle MBP connection stayed open past 1s after RevokeAPIKey")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("MBP immediate revocation took %v, want <500ms", elapsed)
	}
}

func TestMBPWrite_InlineRelTypeSupersedesAndConflict(t *testing.T) {
	env := newMatrixEnv(t)
	const vault = "mbp-inline-rel"
	if err := env.store.SetVaultConfig(auth.VaultConfig{Name: vault, Public: false}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}
	token, _, err := env.store.GenerateAPIKey(vault, "mbp-writer", auth.ModeFull, nil)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	client := dialMBP(t, env.addr, token, vault)

	rOld := client.request(mbp.TypeWrite, &mbp.WriteRequest{
		Vault:   vault,
		Concept: "old-policy",
		Content: "Initial retention policy is 30 days.",
	})
	if rOld.frameType != mbp.TypeWriteOK {
		t.Fatalf("write old = 0x%02X %q, want WRITE_OK", rOld.frameType, rOld.message)
	}
	var oldResp mbp.WriteResponse
	if err := mbp.DecodeMsgpack(rOld.payload, &oldResp); err != nil {
		t.Fatalf("decode old WriteResponse: %v", err)
	}

	rNew := client.request(mbp.TypeWrite, &mbp.WriteRequest{
		Vault:   vault,
		Concept: "new-policy",
		Content: "Updated retention policy is 90 days.",
		Relationships: []mbp.InlineRelationship{
			{TargetID: oldResp.ID, RelType: "supersedes", Weight: 0.9},
		},
	})
	if rNew.frameType != mbp.TypeWriteOK {
		t.Fatalf("write new with rel_type supersedes = 0x%02X %q, want WRITE_OK", rNew.frameType, rNew.message)
	}

	oldID, err := storage.ParseULID(oldResp.ID)
	if err != nil {
		t.Fatalf("ParseULID: %v", err)
	}
	oldEngram, err := env.pstore.GetEngram(context.Background(), env.pstore.ResolveVaultPrefix(vault), oldID)
	if err != nil {
		t.Fatalf("GetEngram old: %v", err)
	}
	if oldEngram.ValidUntil.IsZero() {
		t.Fatalf("MBP inline rel_type=supersedes did not stamp ValidUntil on target engram %s", oldResp.ID)
	}

	rConflict := client.request(mbp.TypeWrite, &mbp.WriteRequest{
		Vault:   vault,
		Concept: "conflict-policy",
		Content: "Conflicting relation and rel_type must be rejected.",
		Relationships: []mbp.InlineRelationship{
			{TargetID: oldResp.ID, Relation: "supports", RelType: "contradicts", Weight: 0.8},
		},
	})
	if !rConflict.isError() || rConflict.code != mbp.ErrInvalidEngram {
		t.Fatalf("conflicting Relation/RelType reply = frame 0x%02X code=%d msg=%q, want ErrInvalidEngram", rConflict.frameType, rConflict.code, rConflict.message)
	}

	for _, tc := range []struct {
		name     string
		relation string
		relType  string
	}{
		{name: "upper relation lower rel_type", relation: "SUPERSEDES", relType: "supersedes"},
		{name: "lower relation upper rel_type", relation: "supersedes", relType: "SUPERSEDES"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rBase := client.request(mbp.TypeWrite, &mbp.WriteRequest{
				Vault:   vault,
				Concept: "base-" + tc.name,
				Content: "Base policy for " + tc.name,
			})
			if rBase.frameType != mbp.TypeWriteOK {
				t.Fatalf("write base = 0x%02X %q", rBase.frameType, rBase.message)
			}
			var baseResp mbp.WriteResponse
			if err := mbp.DecodeMsgpack(rBase.payload, &baseResp); err != nil {
				t.Fatalf("decode base: %v", err)
			}
			rRep := client.request(mbp.TypeWrite, &mbp.WriteRequest{
				Vault:   vault,
				Concept: "replacement-" + tc.name,
				Content: "Replacement policy for " + tc.name,
				Relationships: []mbp.InlineRelationship{
					{TargetID: baseResp.ID, Relation: tc.relation, RelType: tc.relType, Weight: 0.9},
				},
			})
			if rRep.frameType != mbp.TypeWriteOK {
				t.Fatalf("write replacement = 0x%02X %q, want WRITE_OK", rRep.frameType, rRep.message)
			}
			baseID, _ := storage.ParseULID(baseResp.ID)
			baseEng, err := env.pstore.GetEngram(context.Background(), env.pstore.ResolveVaultPrefix(vault), baseID)
			if err != nil {
				t.Fatalf("GetEngram base: %v", err)
			}
			if baseEng.ValidUntil.IsZero() {
				t.Fatalf("%s: mixed-case supersedes did not stamp ValidUntil on %s", tc.name, baseResp.ID)
			}
		})
	}
}

type helloHookEngine struct {
	mbp.EngineAPI
	onHello func()
}

func (e *helloHookEngine) Hello(ctx context.Context, req *mbp.HelloRequest) (*mbp.HelloResponse, error) {
	resp, err := e.EngineAPI.Hello(ctx, req)
	if err == nil && e.onHello != nil {
		e.onHello()
	}
	return resp, err
}

func TestMBP_RevocationDuringHelloRejectsConnection(t *testing.T) {
	opts := storage.DefaultOptions()
	opts.FS = vfs.NewMem()
	db := v2test.New(t)
	pstore := v2bridge.New(db, policy.NewSystemClock())
	ftsIdx := fts.NewV2Index(pstore)
	embedder := activation.NewNoopEmbedder()
	authStore := auth.NewV2Store(db, policy.NewSystemClock())
	triggers := trigger.New(pstore, trigger.NewFTSAdapter(ftsIdx), nil, embedder)
	eng := engine.NewEngine(engine.EngineConfig{
		Store:            pstore,
		AuthStore:        authStore,
		FTSIndex:         ftsIdx,
		ActivationEngine: activation.New(pstore, activation.NewFTSAdapter(ftsIdx), nil, embedder),
		TriggerSystem:    triggers,
		Embedder:         embedder,
	})
	t.Cleanup(func() {
		eng.Stop()
		pstore.Close()
	})

	const vault = "mbp-hello-revoke-vault"
	if err := authStore.SetVaultConfig(auth.VaultConfig{Name: vault, Public: false}); err != nil {
		t.Fatalf("SetVaultConfig: %v", err)
	}
	token, key, err := authStore.GenerateAPIKey(vault, "mbp-hello-race", auth.ModeFull, nil)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}

	hooked := &helloHookEngine{
		EngineAPI: eng,
		onHello: func() {
			_ = authStore.RevokeAPIKey(vault, key.ID)
		},
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := mbp.NewServer(ln.Addr().String(), hooked, authStore, nil)
	reg := stream.NewRegistry(stream.DefaultConfig())
	srv.SetStreamRegistry(reg)
	served := make(chan error, 1)
	go func() { served <- srv.ServeListener(context.Background(), ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		<-served
	})

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	helloPayload, err := mbp.EncodeMsgpack(&mbp.HelloRequest{
		Version:    "1",
		AuthMethod: "token",
		Token:      token,
		Vault:      vault,
	})
	if err != nil {
		t.Fatalf("EncodeMsgpack: %v", err)
	}
	if err := mbp.WriteFrame(conn, &mbp.Frame{
		Version:       0x01,
		Type:          mbp.TypeHello,
		CorrelationID: 1,
		PayloadLength: uint32(len(helloPayload)),
		Payload:       helloPayload,
	}); err != nil {
		t.Fatalf("WriteFrame HELLO: %v", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	reply, readErr := mbp.ReadFrame(conn)
	if readErr == nil && reply.Type == mbp.TypeHelloOK {
		t.Fatalf("MBP accepted HELLO after key was revoked during handshake")
	}
	if readErr == nil && reply.Type == mbp.TypeError {
		var errResp mbp.ErrorPayload
		if decErr := mbp.DecodeMsgpack(reply.Payload, &errResp); decErr != nil {
			t.Fatalf("decode error frame: %v", decErr)
		}
		if errResp.Code != mbp.ErrAuthFailed {
			t.Fatalf("error code = %d, want ErrAuthFailed (%d)", errResp.Code, mbp.ErrAuthFailed)
		}
	}
	if reg.ActiveCount() != 0 {
		t.Fatalf("stream registry still has %d active handles after rejected HELLO", reg.ActiveCount())
	}
}
