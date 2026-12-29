package hnsw

import (
	"testing"
)

func TestDotRejectsShortSlice(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("dot read past slice length")
		}
	}()
	dot(make([]float32, 8), make([]float32, 7, 8))
}
