package clusterwire

import (
	"context"
	"crypto/hmac"
	"encoding/binary"
	"errors"
	"io"
	"iter"
	"time"

	"github.com/scrypster/muninndb/internal/v2/replication"
)

type chain struct {
	key, tag replication.Digest
}

func (c *chain) write(w io.Writer, b []byte) error {
	c.tag = mac(c.key, c.tag[:], b)
	header := binary.BigEndian.AppendUint32(nil, uint32(len(b)))
	header = append(header, c.tag[:]...)
	if _, err := w.Write(header); err != nil {
		return err
	}
	_, err := w.Write(b)
	return err
}

func (b *responseBody) frameError() error {
	if cause := context.Cause(b.ctx); errors.Is(cause, replication.ErrUnavailable) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	if err := b.ctx.Err(); err != nil {
		return err
	}
	return replication.ErrCorrupt
}

func (b *responseBody) expectEOF() error {
	var extra [1]byte
	n, err := b.Read(extra[:])
	if n != 0 {
		return replication.ErrCorrupt
	}
	if err != io.EOF {
		return b.frameError()
	}
	return nil
}

func (c *chain) read(r *responseBody, limit int64) ([]byte, error) {
	if r.ctx.Err() != nil {
		return nil, r.frameError()
	}
	var header [36]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, r.frameError()
	}
	size := binary.BigEndian.Uint32(header[:])
	if int64(size) > limit {
		return nil, replication.ErrCorrupt
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, r.frameError()
	}
	tag := mac(c.key, c.tag[:], data)
	if !hmac.Equal(header[4:], tag[:]) {
		return nil, replication.ErrAuthentication
	}
	c.tag = tag
	return data, nil
}

func encodeChunk(c replication.Chunk) []byte {
	b := make([]byte, 0, len(c.Key)+len(c.Value)+8)
	b = binary.BigEndian.AppendUint32(b, c.CRC32C)
	b = binary.BigEndian.AppendUint32(b, uint32(len(c.Key)))
	b = append(b, c.Key...)
	return append(b, c.Value...)
}

type snapshot struct {
	manifest replication.Manifest
	body     *responseBody
	timeout  time.Duration
	frames   chain
	limit    int64
}

func (s *snapshot) Close()                         { s.body.Close() }
func (s *snapshot) Manifest() replication.Manifest { return s.manifest }

func (s *snapshot) readFrame(final bool) ([]byte, error) {
	s.body.timer.Reset(s.timeout)
	defer s.body.timer.Stop()
	b, err := s.frames.read(s.body, min(s.limit, replication.MaxFrame))
	if err != nil || !final {
		return b, err
	}
	if len(b) != 0 {
		return nil, replication.ErrCorrupt
	}
	return nil, s.body.expectEOF()
}

func (s *snapshot) Chunks(ctx context.Context) iter.Seq2[replication.Chunk, error] {
	return func(yield func(replication.Chunk, error) bool) {
		stop := context.AfterFunc(ctx, func() { s.body.cancel(ctx.Err()) })
		defer stop()
		for i := uint64(0); ; i++ {
			if err := ctx.Err(); err != nil {
				yield(replication.Chunk{}, err)
				return
			}
			final := i == s.manifest.Count
			b, err := s.readFrame(final)
			if err != nil {
				yield(replication.Chunk{}, err)
				return
			}
			if final {
				return
			}
			if len(b) < 8 || binary.BigEndian.Uint32(b[4:]) > uint32(len(b)-8) {
				yield(replication.Chunk{}, replication.ErrCorrupt)
				return
			}
			s.limit -= int64(len(b))
			end := 8 + int(binary.BigEndian.Uint32(b[4:]))
			chunk := replication.Chunk{Record: replication.Record{Key: b[8:end], Value: b[end:]}, CRC32C: binary.BigEndian.Uint32(b)}
			if !yield(chunk, nil) {
				return
			}
		}
	}
}
