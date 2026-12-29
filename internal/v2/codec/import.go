package codec

import "github.com/scrypster/muninndb/internal/v2/prefix"

func importedKind(key []byte) (byte, error) {
	if len(key) == 33 && key[0] == prefix.ProviderHealth {
		return 0, nil
	}
	if err := prefix.ValidateReplicatedKey(key); err != nil {
		return 0, err
	}
	if key[0] == prefix.DatasetGlobal {
		return key[1], nil
	}
	return key[49], nil
}

func EncodeImportedFields(key, payload []byte) ([]byte, error) {
	kind, err := importedKind(key)
	if err != nil {
		return nil, err
	}
	return EncodeEnvelope(KindImportedFields, CurrentVersion, append([]byte{key[0], kind}, payload...))
}

func DecodeImportedFields(key, raw []byte) ([]byte, error) {
	kind, err := importedKind(key)
	if err != nil {
		return nil, err
	}
	data, err := DecodeEnvelope(raw, KindImportedFields, CurrentVersion)
	if err != nil {
		return nil, err
	}
	if len(data) < 2 || data[0] != key[0] || data[1] != kind {
		return nil, ErrPrefixKindMismatch
	}
	return data[2:], nil
}
