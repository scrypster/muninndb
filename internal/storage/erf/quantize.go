package erf

import (
	"encoding/binary"
	"math"
)

const quantizationHeader = 8

func quantizedSize(vec []float32) int {
	if len(vec) == 0 {
		return 0
	}
	return quantizationHeader + len(vec)
}

func EncodeQuantizedEmbedding(vec []float32) []byte {
	return appendQuantizedEmbedding(nil, vec)
}

func appendQuantizedEmbedding(buf []byte, vec []float32) []byte {
	if len(vec) == 0 {
		return buf
	}
	low, high := vec[0], vec[0]
	for _, v := range vec[1:] {
		if v < low {
			low = v
		}
		if v > high {
			high = v
		}
	}
	scale := (high - low) / 255
	if scale == 0 {
		scale = 1
	}

	offset := len(buf)
	buf = append(buf, make([]byte, quantizedSize(vec))...)
	encoded := buf[offset:]
	binary.BigEndian.PutUint32(encoded[:4], math.Float32bits(scale))
	binary.BigEndian.PutUint32(encoded[4:8], math.Float32bits(low))
	for i, v := range vec {
		normalized := (v - low) / scale
		encoded[quantizationHeader+i] = byte(int8(math.Round(float64(normalized)) - 128))
	}
	return buf
}

func DecodeQuantizedEmbedding(encoded []byte) []float32 {
	if len(encoded) < quantizationHeader {
		return nil
	}
	scale := math.Float32frombits(binary.BigEndian.Uint32(encoded[:4]))
	low := math.Float32frombits(binary.BigEndian.Uint32(encoded[4:8]))
	values := encoded[quantizationHeader:]
	out := make([]float32, len(values))
	for i, v := range values {
		out[i] = (float32(int8(v))+128)*scale + low
	}
	return out
}
