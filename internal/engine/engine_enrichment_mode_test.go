package engine

import (
	"context"
	"testing"

	"github.com/scrypster/muninndb/internal/v2/v2test"

	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testEnvWithInlineMode(t *testing.T, mode string) (*Engine, func()) {
	t.Helper()
	e, authStore, _, cleanup := testEnvWithAuth(t)
	if err := authStore.SetVaultConfig(auth.VaultConfig{
		Name:       "test-vault",
		Public:     true,
		Plasticity: &auth.PlasticityConfig{InlineEnrichment: &mode},
	}); err != nil {
		cleanup()
		t.Fatal(err)
	}
	return e, cleanup
}

func TestWrite_DisabledMode_CallerSummaryStored(t *testing.T) {
	eng, cleanup := testEnvWithInlineMode(t, "disabled")
	defer cleanup()
	ctx := context.Background()

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "test-vault",
		Concept: "test concept",
		Content: "some content",
		Summary: "caller provided summary",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	readResp, err := eng.Read(ctx, &mbp.ReadRequest{
		Vault: "test-vault",
		ID:    resp.ID,
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	if readResp.Summary != "caller provided summary" {
		t.Errorf("Summary = %q, want %q", readResp.Summary, "caller provided summary")
	}
}

func TestWrite_BackgroundOnlyMode_CallerSummaryIgnored(t *testing.T) {
	eng, cleanup := testEnvWithInlineMode(t, "background_only")
	defer cleanup()
	ctx := context.Background()

	resp, err := eng.Write(ctx, &mbp.WriteRequest{
		Vault:   "test-vault",
		Concept: "test concept",
		Content: "some content",
		Summary: "should be ignored",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	readResp, err := eng.Read(ctx, &mbp.ReadRequest{
		Vault: "test-vault",
		ID:    resp.ID,
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	if readResp.Summary != "" {
		t.Errorf("Summary = %q, want empty string (background_only should ignore caller data)", readResp.Summary)
	}
}

func TestWriteBatch_DisabledMode_CallerSummaryStored(t *testing.T) {
	eng, cleanup := testEnvWithInlineMode(t, "disabled")
	defer cleanup()
	ctx := context.Background()

	reqs := []*mbp.WriteRequest{
		{
			Vault:   "test-vault",
			Concept: "batch concept",
			Content: "batch content",
			Summary: "batch caller summary",
		},
	}

	responses, errs := eng.WriteBatch(ctx, reqs)
	if errs[0] != nil {
		t.Fatalf("WriteBatch: %v", errs[0])
	}

	readResp, err := eng.Read(ctx, &mbp.ReadRequest{
		Vault: "test-vault",
		ID:    responses[0].ID,
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	if readResp.Summary != "batch caller summary" {
		t.Errorf("Summary = %q, want %q", readResp.Summary, "batch caller summary")
	}
}

func TestWriteEntityRelationshipsRespectInlineMode(t *testing.T) {
	for _, tc := range []struct {
		mode      string
		wantFlags uint16
	}{
		{"caller_preferred", plugin.DigestRelationships},
		{"caller_only", plugin.DigestRelationships | plugin.DigestEnrich},
		{"disabled", plugin.DigestRelationships | plugin.DigestEnrich},
		{"background_only", 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			e, cleanup := testEnvWithInlineMode(t, tc.mode)
			defer cleanup()
			const vault = "test-vault"
			ws := e.store.ResolveVaultPrefix(vault)
			req := &mbp.WriteRequest{Vault: vault, Concept: "ceramics", Content: "The gas kiln fires clay.", EntityRelationships: []mbp.InlineEntityRelationship{
				{FromEntity: "kiln", ToEntity: "clay", RelType: "fires", Weight: 0.8},
			}}
			single, err := e.Write(t.Context(), req)
			require.NoError(t, err)
			req.Content = "The electric kiln also fires clay."
			batch, errs := e.WriteBatch(t.Context(), []*mbp.WriteRequest{req})
			require.NoError(t, errs[0])
			e.WaitWriteTimeIdle()
			for _, resp := range []*mbp.WriteResponse{single, batch[0]} {
				id, err := storage.ParseULID(resp.ID)
				require.NoError(t, err)
				got := engramRelationships(t, e, ws, id)
				if tc.mode == "background_only" {
					assert.Empty(t, got)
				} else {
					require.Len(t, got, 1)
					assert.Equal(t, "fires", got[0].RelType)
					assert.Equal(t, float32(0.8), got[0].Weight)
				}
				assert.Equal(t, tc.wantFlags, digestFlags(t, e, ws, id)&(plugin.DigestRelationships|plugin.DigestEnrich))
			}
		})
	}
}

func TestCallerOnlySkipsEnrichmentForEachCallerStage(t *testing.T) {
	e, cleanup := testEnvWithInlineMode(t, "caller_only")
	defer cleanup()
	const vault = "test-vault"
	target, err := e.Write(t.Context(), &mbp.WriteRequest{Vault: vault, Concept: "kiln", Content: "The kiln is ready."})
	require.NoError(t, err)
	reqs := []*mbp.WriteRequest{
		{Content: "Ceramic types.", TypeLabel: "fact"},
		{Content: "The clay is dry.", Entities: []mbp.InlineEntity{{Name: "clay"}}},
		{Content: "The clay is ready.", Summary: "Ready."},
		{Content: "The firing schedule.", Relationships: []mbp.InlineRelationship{{TargetID: target.ID, Relation: "depends_on", Weight: 0.9}}},
	}
	for _, req := range reqs {
		req.Vault = vault
		req.Concept = "firing"
	}
	ws := e.store.ResolveVaultPrefix(vault)
	batch, errs := e.WriteBatch(t.Context(), reqs)
	e.WaitWriteTimeIdle()
	id, err := storage.ParseULID(target.ID)
	require.NoError(t, err)
	require.Zero(t, digestFlags(t, e, ws, id)&plugin.DigestEnrich)
	for i, resp := range batch {
		require.NoError(t, errs[i])
		id, err := storage.ParseULID(resp.ID)
		require.NoError(t, err)
		assert.NotZero(t, digestFlags(t, e, ws, id)&plugin.DigestEnrich, reqs[i].Content)
	}
}

func TestWritePartialEntityFailureKeepsStagePending(t *testing.T) {
	e, store, cleanup := testEnvWithEngineStore(t, v2test.New(t), func(s *v2bridge.Store) storage.EngineStore { return partialEntityStore{s} })
	defer cleanup()
	ws := store.ResolveVaultPrefix("default")
	req := &mbp.WriteRequest{
		Vault: "default", Concept: "kiln", Content: "The kiln is broken.", Summary: "Needs repair.",
		Entities: []mbp.InlineEntity{{Name: "broken"}, {Name: "kiln"}},
	}
	resp, err := e.Write(t.Context(), req)
	require.NoError(t, err)
	e.WaitWriteTimeIdle()
	id, err := storage.ParseULID(resp.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"kiln"}, engramEntities(t, e, ws, id))
	flags := digestFlags(t, e, ws, id)
	require.NotZero(t, flags&plugin.DigestSummarized)
	require.Zero(t, flags&(plugin.DigestEntities|plugin.DigestEnrich))
}

type partialEntityStore struct{ *v2bridge.Store }

func (s partialEntityStore) WriteInlineEntity(ctx context.Context, ws [8]byte, id storage.ULID, r storage.EntityRecord) error {
	if r.Name == "broken" {
		return codec.ErrMalformedPayload
	}
	return s.Store.WriteInlineEntity(ctx, ws, id, r)
}
