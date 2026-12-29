package spaces

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"strconv"
	"strings"
)

type SpaceID [sha256.Size]byte

type SpaceSpec struct {
	Provider      string
	EndpointID    string
	Model         string
	Revision      string
	Dim           int
	Pooling       string
	QueryPrefix   string
	PassagePrefix string
	Truncation    string
	Normalization string
	Quantization  string
}

func EmbeddedSpec(dim int) SpaceSpec {
	return SpaceSpec{
		Provider: "embedded", EndpointID: "embedded", Model: "external", Revision: "1", Dim: dim,
		Pooling: "unspecified", Truncation: "unspecified", Normalization: "unspecified", Quantization: "float32",
	}
}

func (s SpaceSpec) ID() (SpaceID, error) {
	if _, err := VectorBytes(s.Dim, 1); err != nil {
		return SpaceID{}, err
	}
	if strings.Trim(s.EndpointID, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") != "" {
		return SpaceID{}, errors.New("use a non-secret endpoint identifier, never a URL or credentials")
	}
	for _, field := range []string{s.Provider, s.EndpointID, s.Model, s.Revision, s.Pooling, s.Truncation, s.Normalization, s.Quantization} {
		if strings.TrimSpace(field) == "" {
			return SpaceID{}, errors.New("incomplete embedding space specification")
		}
	}
	var data []byte
	for _, field := range []string{s.Provider, s.EndpointID, s.Model, s.Revision, strconv.Itoa(s.Dim), s.Pooling, s.QueryPrefix, s.PassagePrefix, s.Truncation, s.Normalization, s.Quantization} {
		data = binary.AppendUvarint(data, uint64(len(field)))
		data = append(data, field...)
	}
	return sha256.Sum256(data), nil
}

func VectorBytes(dim, count int) (int, error) {
	if dim < 1 || dim > math.MaxUint16 {
		return 0, errors.New("embedding dimension outside [1, 65535]")
	}
	stride := dim * 4
	if count < 0 || count > math.MaxInt/stride {
		return 0, errors.New("invalid vector allocation size")
	}
	return count * stride, nil
}

func ValidateVector(dim int, vector []float32) error {
	if _, err := VectorBytes(dim, 1); err != nil {
		return err
	}
	if len(vector) != dim {
		return errors.New("vector width does not match space")
	}
	var squared float64
	for _, x := range vector {
		squared += float64(x) * float64(x)
	}
	if !(squared > 0) || math.IsInf(squared, 0) {
		return errors.New("vector norm must be finite and nonzero")
	}
	return nil
}
