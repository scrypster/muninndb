package storage

import (
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

const (
	DigestEmbed       = 0x02
	DigestEmbedFailed = 0x80
)

type DigestUpdate struct {
	ID                  [16]byte
	Applied, Failed     uint16
	InputRev, RecordRev uint64
	Live                bool
}

func PrepareDigestUpdate(u DigestUpdate) (Prepared, error) {
	if u.ID == [16]byte{} || u.InputRev == 0 {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdDomain, u, 0, updateDigest), nil
}

func updateDigest(w *cmdScratch, s prefix.Scope, now int64, u DigestUpdate) (any, error) {
	h, ok, err := readHeaderScratch(w, s, u.ID)
	if err != nil {
		return nil, err
	}
	if u.Live && (!ok || h.State.IsRetired() || h.HasValidUntil() && h.ValidUntilNs <= now) {
		return nil, ErrTargetNotLive
	}
	if !ok {
		return nil, ErrNotFound
	}
	if h.InputRev != u.InputRev || u.RecordRev != 0 && u.RecordRev != h.RecordRev {
		return nil, ErrConflict
	}
	for bit := uint16(1); bit <= 128; bit <<= 1 {
		if (u.Applied|u.Failed)&bit == 0 {
			continue
		}
		key := prefix.DigestStateKey(s, u.ID, uint8(bit), [32]byte{})
		row, found, err := scratchRow(w, key, codec.DecodeDigestState)
		if err != nil {
			return nil, err
		}
		if found && row.InputRev == h.InputRev && row.Status == codec.DigestStatusApplied {
			continue
		}
		row.Stage, row.InputRev, row.UpdatedAtNs = uint8(bit), h.InputRev, now
		row.Status = codec.DigestStatusFailed
		if u.Applied&bit != 0 {
			row.Status = codec.DigestStatusApplied
			row.StageRev++
		}
		raw, err := codec.EncodeDigestState(row)
		if err != nil {
			return nil, err
		}
		w.Set(key, raw)
	}
	return nil, nil
}
