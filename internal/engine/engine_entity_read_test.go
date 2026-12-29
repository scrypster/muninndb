package engine

import (
	"context"
	"io"
	"testing"

	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/v2bridge"
	"github.com/scrypster/muninndb/internal/transport/mbp"
	"github.com/scrypster/muninndb/internal/v2/v2test"
	"github.com/stretchr/testify/require"
)

type entityReadFailure struct {
	*v2bridge.Store
	err error
}

func (s entityReadFailure) GetEntityRecord(context.Context, [8]byte, string) (*storage.EntityRecord, error) {
	return nil, s.err
}

func TestRead_PropagatesEntityStorageErrorAndChecksCanceledContextOnEmptyScans(t *testing.T) {
	for _, failure := range []error{storage.ErrCorruptEntityRecord, io.ErrUnexpectedEOF} {
		t.Run(failure.Error(), func(t *testing.T) {
			eng, _, stop := testEnvWithEngineStore(t, v2test.New(t), func(s *v2bridge.Store) storage.EngineStore { return entityReadFailure{s, failure} })
			defer stop()
			resp, err := eng.Write(t.Context(), &mbp.WriteRequest{Vault: "test", Concept: "notes", Content: "Ada wrote notes", Entities: []mbp.InlineEntity{{Name: "Ada", Type: "person"}}})
			require.NoError(t, err)
			read, err := eng.Read(t.Context(), &mbp.ReadRequest{Vault: "test", ID: resp.ID, ReadOnly: true})
			if failure == storage.ErrCorruptEntityRecord {
				require.NoError(t, err)
				require.Equal(t, []mbp.InlineEntity{{Name: "Ada"}}, read.Entities)
			} else {
				require.ErrorIs(t, err, failure)
				require.Nil(t, read)
			}
		})
	}
	eng, stop := testEnv(t)
	defer stop()
	resp, err := eng.Write(t.Context(), &mbp.WriteRequest{Vault: "test", Concept: "empty links", Content: "No entities or relationships"})
	require.NoError(t, err)
	req := &mbp.ReadRequest{Vault: "test", ID: resp.ID, ReadOnly: true}
	warm, err := eng.Read(t.Context(), req)
	require.NoError(t, err)
	require.Empty(t, warm.Entities)
	require.Empty(t, warm.EntityRelationships)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	read, err := eng.Read(ctx, req)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, read)
}
