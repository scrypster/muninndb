package upgrade

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"maps"

	"github.com/cockroachdb/pebble"
)

type Group struct{ Family, Vault string }
type Summary struct {
	Rows   uint64
	Digest [32]byte
}

func summarize(work *pebble.DB, side byte, read func(func(Tuple) error) error) (map[Group]Summary, error) {
	var sequence uint64
	err := read(func(t Tuple) error {
		if len(t.Family) == 0 || len(t.Family) > 255 || len(t.Vault) != 0 && len(t.Vault) != 8 {
			return errors.New("invalid canonical tuple")
		}
		h := sha256.New()
		for _, field := range t.Fields {
			frame(h, field)
		}
		k := append([]byte{0x4b, side, byte(len(t.Family))}, t.Family...)
		k = append(k, byte(len(t.Vault)))
		k = append(k, t.Vault...)
		k = h.Sum(k)
		sequence++
		return work.Set(binary.BigEndian.AppendUint64(k, sequence), nil, pebble.NoSync)
	})
	if err != nil {
		return nil, err
	}
	result := make(map[Group]Summary)
	var last Group
	var h hash.Hash
	err = scan(work, []byte{0x4b, side}, []byte{0x4b, side + 1}, func(k, v []byte) error {
		end := 3 + int(k[2])
		group := Group{string(k[3:end]), string(k[end+1 : len(k)-40])}
		if group != last {
			last = group
			h = sha256.New()
		}
		h.Write(k[len(k)-40 : len(k)-8])
		result[group] = Summary{result[group].Rows + 1, [32]byte(h.Sum(nil))}
		return nil
	})
	return result, err
}

func verify(d decoder, db pebble.Reader, t Target) error {
	src, err := summarize(d.scratch, 0xf0, func(emit func(Tuple) error) error {
		return d.read(func(r Record) error {
			if r.Disposition == Rebuild {
				return nil
			}
			return emit(r.Tuple)
		})
	})
	if err != nil {
		return err
	}
	dst, err := summarize(d.scratch, 0xf1, func(emit func(Tuple) error) error { return t.ScanCanonical(db, emit) })
	if err != nil {
		return err
	}
	if !maps.Equal(src, dst) {
		for g, s := range src {
			if s != dst[g] {
				return fmt.Errorf("canonical verification failed: %s, source rows %d, target rows %d", g.Family, s.Rows, dst[g].Rows)
			}
		}
		return errors.New("unexpected canonical families on target")
	}
	return t.CheckIndexes(db)
}
