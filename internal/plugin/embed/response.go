package embed

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
)

type embedding []float32
type embeddingRows []embedding

func (v *embedding) UnmarshalJSON(data []byte) error {
	if len(data) < 2 || data[0] != '[' {
		return errors.New("expected embedding array")
	}
	components := data[1 : len(data)-1]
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

func decodeEmbeddings(provider string, body io.Reader, response any) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("%s embed: %w", provider, err)
	}
	if err := json.Unmarshal(data, response); err != nil {
		if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			return fmt.Errorf("%s embed: invalid response value", provider)
		}
		return fmt.Errorf("%s decode: %w", provider, err)
	}
	return nil
}

func (rows embeddingRows) validate(provider string, count, dimension int) error {
	if len(rows) != count {
		return fmt.Errorf("%s embed: received %d embeddings for %d texts", provider, len(rows), count)
	}
	for i, row := range rows {
		if len(row) != dimension {
			return fmt.Errorf("%s embed: row %d has dimension %d, expected %d", provider, i, len(row), dimension)
		}
		if !slices.ContainsFunc(row, func(v float32) bool { return v != 0 }) {
			return fmt.Errorf("%s embed: empty or all-zero vector at row %d", provider, i)
		}
	}
	return nil
}

func (rows embeddingRows) probeDimension(provider string) (int, error) {
	var dimension int
	if len(rows) == 1 {
		dimension = len(rows[0])
	}
	if err := rows.validate(provider, 1, dimension); err != nil {
		return 0, err
	}
	return dimension, nil
}

func (rows embeddingRows) flatten(provider string, count, dimension int) ([]float32, error) {
	if err := rows.validate(provider, count, dimension); err != nil {
		return nil, err
	}
	if len(rows) == 1 {
		return rows[0], nil
	}
	result := make([]float32, 0, count*dimension)
	for _, row := range rows {
		result = append(result, row...)
	}
	return result, nil
}
