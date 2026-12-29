package embed

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"

	"github.com/scrypster/muninndb/internal/provider"
)

const (
	MinEmbedDim = 1
	MaxEmbedDim = 65535
)

type embedding []float32
type embeddingRows []embedding

func ValidateDimension(dim int) error {
	if dim < MinEmbedDim || dim > MaxEmbedDim {
		return fmt.Errorf("embedding dimension %d out of supported bounds [%d, %d]", dim, MinEmbedDim, MaxEmbedDim)
	}
	return nil
}

func CheckedFlatLen(count, dim int) (int, error) {
	if count < 0 {
		return 0, fmt.Errorf("negative embedding count %d", count)
	}
	if err := ValidateDimension(dim); err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, nil
	}
	if count > math.MaxInt/dim {
		return 0, fmt.Errorf("embedding buffer size overflows int (%d x %d)", count, dim)
	}
	return count * dim, nil
}

func ValidateEmbeddingVector(row []float32) error {
	if err := ValidateDimension(len(row)); err != nil {
		return err
	}
	var normSq float64
	for _, v := range row {
		fv := float64(v)
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return errors.New("embedding contains non-finite value")
		}
		normSq += fv * fv
	}
	if math.IsNaN(normSq) || math.IsInf(normSq, 0) || normSq <= 0 {
		return provider.ErrZeroVector
	}
	return nil
}

func (v *embedding) UnmarshalJSON(data []byte) error {
	if len(data) < 2 || data[0] != '[' {
		return errors.New("expected embedding array")
	}
	components := data[1 : len(data)-1]
	if len(bytes.TrimSpace(components)) == 0 {
		*v = nil
		return nil
	}
	values := make(embedding, 0, 1+bytes.Count(components, []byte(",")))
	for component := range bytes.SplitSeq(components, []byte(",")) {
		value, err := strconv.ParseFloat(string(bytes.TrimSpace(component)), 32)
		if err != nil {
			return errors.New("invalid embedding component")
		}
		values = append(values, float32(value))
	}
	*v = values
	return nil
}

func decodeEmbeddings(providerName string, body io.Reader, response any) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("%s embed: %w", providerName, err)
	}
	if err := json.Unmarshal(data, response); err != nil {
		if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			return fmt.Errorf("%s embed: invalid response value", providerName)
		}
		return fmt.Errorf("%s decode: %w", providerName, err)
	}
	return nil
}

func (rows embeddingRows) validate(providerName string, count, dimension int) error {
	if len(rows) != count {
		return fmt.Errorf("%s embed: received %d embeddings for %d texts", providerName, len(rows), count)
	}
	if err := ValidateDimension(dimension); err != nil {
		return fmt.Errorf("%s embed: %w", providerName, err)
	}
	for i, row := range rows {
		if len(row) != dimension {
			return fmt.Errorf("%s embed: row %d has dimension %d, expected %d", providerName, i, len(row), dimension)
		}
		if err := ValidateEmbeddingVector(row); err != nil {
			return fmt.Errorf("%s embed: row %d: %w", providerName, i, err)
		}
	}
	return nil
}

func (rows embeddingRows) probeDimension(providerName string) (int, error) {
	if len(rows) != 1 {
		return 0, fmt.Errorf("%s embed: received %d embeddings for 1 probe text", providerName, len(rows))
	}
	dimension := len(rows[0])
	if err := rows.validate(providerName, 1, dimension); err != nil {
		return 0, err
	}
	return dimension, nil
}

func (rows embeddingRows) flatten(providerName string, count, dimension int) ([]float32, error) {
	if err := rows.validate(providerName, count, dimension); err != nil {
		return nil, err
	}
	if len(rows) == 1 {
		return rows[0], nil
	}
	total, err := CheckedFlatLen(count, dimension)
	if err != nil {
		return nil, fmt.Errorf("%s embed: %w", providerName, err)
	}
	result := make([]float32, 0, total)
	for _, row := range rows {
		result = append(result, row...)
	}
	return result, nil
}
