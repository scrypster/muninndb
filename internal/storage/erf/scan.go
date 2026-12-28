package erf

import (
	"bytes"
	"io"

	"github.com/vmihailenco/msgpack/v5"
)

type ScanDecoder struct {
	meta    EngramMeta
	reader  bytes.Buffer
	decoder msgpack.Decoder
	tags    [][]byte
	content []byte
}

func (d *ScanDecoder) Decode(id [16]byte, data []byte) (*EngramMeta, [][]byte, error) {
	if err := CheckID(id, data); err != nil {
		return nil, nil, err
	}
	fields, err := readRecord(data, d.content[:0])
	if err != nil {
		return nil, nil, err
	}
	if fields.flags&FlagContentCompressed != 0 {
		d.content = fields.content
	}
	tags, err := d.decodeTags(fields.tags)
	if err != nil {
		return nil, nil, err
	}
	decodeMeta(data, &d.meta)
	return &d.meta, tags, nil
}

func (d *ScanDecoder) decodeTags(data []byte) ([][]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	d.reader = *bytes.NewBuffer(data)
	d.decoder.Reset(&d.reader)
	n, err := d.decoder.DecodeArrayLen()
	if err != nil || n <= 0 {
		return nil, err
	}
	d.tags = d.tags[:0]
	for range n {
		length, err := d.decoder.DecodeBytesLen()
		if err != nil {
			return nil, err
		}
		if length > d.reader.Len() {
			return nil, io.ErrUnexpectedEOF
		}
		d.tags = append(d.tags, d.reader.Next(max(0, length)))
	}
	return d.tags, nil
}
