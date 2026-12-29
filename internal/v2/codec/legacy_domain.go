package codec

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"

	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/vmihailenco/msgpack/v5"
)

func DecodeDomainRow[T any](key, raw []byte, decode func([]byte) (T, error)) (T, error) {
	var v T
	if len(raw)+len(key) > MaxSingleRowBytes {
		return v, ErrPayloadTooLarge
	}
	if len(raw) < 3 || raw[2] != KindImportedFields {
		return decode(raw)
	}
	data, err := DecodeImportedFields(key, raw)
	if err != nil {
		return v, err
	}
	switch any(&v).(type) {
	case *APIKey:
		if key[0] != prefix.DatasetGlobal || key[1] != prefix.KindGlobalAPIKey {
			return v, ErrPrefixKindMismatch
		}
	case *Capability:
		if key[0] != prefix.DatasetGlobal || key[1] != prefix.KindGlobalCapability {
			return v, ErrPrefixKindMismatch
		}
	}
	err = readImportedDomain(key, data, &v)
	return v, err
}

func readImportedDomain(key, data []byte, target any) error {
	be := binary.BigEndian
	switch v := target.(type) {
	case *APIKey:
		if len(key) != 50 || key[0] != prefix.DatasetGlobal || json.Unmarshal(data, v) != nil || len(v.StorageHash) != 16 {
			return ErrMalformedPayload
		}
		v.KeyHash = sha256.Sum256(v.StorageHash)
		if !bytes.Equal(key[18:], v.KeyHash[:]) || !validCredential(*v) {
			return ErrMalformedPayload
		}
	case *Capability:
		if err := readImportedDomain(key, data, (*APIKey)(v)); err != nil || v.ExpiresAt == nil || v.ExpiresAt.IsZero() {
			return ErrMalformedPayload
		}
	case *CredentialIndex:
		_, vault, id, err := prefix.ParseCredentialIndexKey(key)
		if err != nil || len(data) != 32 {
			return ErrMalformedPayload
		}
		*v = CredentialIndex{ID: id, VaultID: vault, KeyHash: [32]byte(data)}
	case *AdminUser:
		if json.Unmarshal(data, v) != nil || len(v.PassHash) == 0 || !bytes.Equal(prefix.GlobalAdminUserKey(prefix.ID16(key[2:]), v.Username), key) {
			return ErrMalformedPayload
		}
	case *VaultConfig:
		if json.Unmarshal(data, v) != nil {
			return ErrMalformedPayload
		}
		_, vault, err := prefix.ParseGlobalVaultConfigKey(key)
		v.VaultID = vault
		return err
	case *ProviderHealth:
		if json.Unmarshal(data, v) != nil {
			return ErrMalformedPayload
		}
		id, err := prefix.ParseProviderHealthKey(key)
		v.BackendID = id
		return err
	case *Coherence:
		if len(data) != 56 {
			return ErrMalformedPayload
		}
		for i := range v.Counters {
			v.Counters[i] = int64(be.Uint64(data[i*8:]))
		}
	case *DreamState:
		if len(data) != 16 {
			return ErrMalformedPayload
		}
		v.LastDreamAtNs = int64(be.Uint64(data))
		v.EngramsAtDream = int64(be.Uint64(data[8:]))
	case *Ordinal, *PASTransition, *Contradiction:
		_, a, b, err := prefix.ParsePairKey(key)
		if err != nil {
			return err
		}
		switch pair := target.(type) {
		case *Ordinal:
			if len(data) != 4 {
				return ErrMalformedPayload
			}
			*pair = Ordinal{a, b, int32(be.Uint32(data))}
		case *PASTransition:
			if len(data) != 4 {
				return ErrMalformedPayload
			}
			*pair = PASTransition{a, b, be.Uint32(data)}
		case *Contradiction:
			var fields [5][]byte
			if msgpack.Unmarshal(data, &fields) != nil || len(fields[3]) != 4 || len(fields[4]) != 2 {
				return ErrMalformedPayload
			}
			*pair = Contradiction{A: a, B: b, ConceptHash: be.Uint32(fields[3]), RelType: RelType(be.Uint16(fields[4]))}
			if len(fields[2]) == 8 {
				pair.DetectedAtNs = int64(be.Uint64(fields[2]))
			}
		}
	case *RecallEvent:
		if err := msgpack.Unmarshal(data, v); err != nil {
			return err
		}
		_, id, err := prefix.ParseRecallEventKey(key)
		v.ID = id
		return err
	case *RecallReadOnlyHeader:
		if err := msgpack.Unmarshal(data, v); err != nil {
			return err
		}
		_, id, err := prefix.ParseRecallReadOnlyHeaderKey(key)
		v.EventID = id
		return err
	case *ProspectiveIntent:
		if err := msgpack.Unmarshal(data, v); err != nil {
			return err
		}
		_, cue, id, err := prefix.ParseProspectiveIntentKey(key)
		v.ID, v.Cue = id, cue
		return err
	case *RecallLabel, *RecallDayMarker:
		if err := msgpack.Unmarshal(data, target); err != nil {
			return err
		}
		_, id, engram, cred, err := prefix.ParseRecallChildKey(key)
		if l, ok := target.(*RecallLabel); ok {
			l.EventID, l.EngramID, l.CredHash = id, engram, cred
		} else {
			m := target.(*RecallDayMarker)
			m.DayID, m.EngramID, m.CredHash = id, engram, cred
		}
		return err
	case *Episode:
		_, id, err := prefix.ParseEpisodeKey(key)
		if err != nil || json.Unmarshal(data, v) != nil || v.ID != id {
			return ErrMalformedPayload
		}
	case *EpisodeFrame:
		_, id, position, err := prefix.ParseEpisodeFrameKey(key)
		if err != nil || json.Unmarshal(data, v) != nil || v.EpisodeID != id || v.Position != position {
			return ErrMalformedPayload
		}
	case *VaultWeights:
		return json.Unmarshal(data, target)
	default:
		return ErrPrefixKindMismatch
	}
	return nil
}
