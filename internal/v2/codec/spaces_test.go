package codec_test

import (
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

func TestSpaceRowValidation(t *testing.T) {
	scope := prefix.Scope{DatasetID: [16]byte{1}, VaultID: [16]byte{2}, IncarnationID: [16]byte{3}}
	space, id := [32]byte{4}, [16]byte{5}
	jobKey := prefix.SpaceObligationKey(scope, space, id)
	cursorKey := append(prefix.VaultKindRange(prefix.VaultPrivateState, scope, prefix.KindPrivSpaceTransitionCursor).Lower, space[:]...)
	snapshotKey := prefix.CalibrationSnapshotKey(scope, space)
	job := codec.SpaceObligation{ID: id, Epoch: 1, InputRev: 1}
	cursor := codec.SpaceTransitionCursor{Enumerated: true, Frozen: map[string]time.Time{"previous": time.Unix(1700000000, 0)}}
	legacy := calibration.Snapshot{Target: calibration.Target{Vault: "import", Profile: calibration.Profile{SpaceID: space, Dim: 2}}, Basis: calibration.NoModelBaseline}
	encode := func(key []byte, record any) []byte {
		t.Helper()
		payload, err := msgpack.Marshal(record)
		require.NoError(t, err)
		raw, err := codec.EncodeImportedFields(key, payload)
		require.NoError(t, err)
		return raw
	}
	ptr, err := codec.EncodeActiveSpacePtr(codec.ActiveSpacePtr{Epoch: 1, HasServing: true})
	require.NoError(t, err)
	for _, validate := range []func([]byte, []byte) error{codec.ValidateReplicatedKeyAndEnvelope, codec.ValidateKeyAndEnvelope} {
		require.NoError(t, validate(jobKey, encode(jobKey, job)))
		require.NoError(t, validate(cursorKey, encode(cursorKey, cursor)))
		require.NoError(t, validate(snapshotKey, encode(snapshotKey, legacy)))
		require.ErrorIs(t, validate(prefix.ActiveSpacePtrKey(scope), ptr), codec.ErrMalformedPayload)
		require.ErrorIs(t, validate(prefix.SpaceObligationKey(scope, space, [16]byte{6}), encode(jobKey, job)), codec.ErrMalformedPayload)
		require.ErrorIs(t, validate(cursorKey, encode(cursorKey, nil)), codec.ErrMalformedPayload)
		require.ErrorIs(t, validate(cursorKey, encode(cursorKey, map[string]any{"After": "", "Enumerated": true, "Unknown": nil})), codec.ErrMalformedPayload)
		require.ErrorIs(t, validate(cursorKey, encode(jobKey, job)), codec.ErrPrefixKindMismatch)
		require.Error(t, validate(jobKey[:len(jobKey)-1], encode(jobKey, job)))
		require.ErrorIs(t, validate(prefix.CalibrationSnapshotKey(scope, [32]byte{7}), encode(snapshotKey, legacy)), codec.ErrMalformedPayload)
	}
}
