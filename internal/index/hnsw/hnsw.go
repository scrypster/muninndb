package hnsw

import (
	"errors"
	"maps"
	"math"
)

const (
	M              = 16
	M0             = 32
	EfConstruction = 200
	EfSearch       = 50
)

type ScoredID struct {
	ID    [16]byte
	Score float64
}

type overlay struct {
	buckets [64]map[[16]byte][]float32
	size    int
	bytes   int64
}

func bucketFor(id [16]byte) int { return int(id[0]^id[7]^id[15]) % 64 }

func (o *overlay) get(id [16]byte) ([]float32, bool) {
	v, ok := o.buckets[bucketFor(id)][id]
	return v, ok
}

func (o *overlay) put(id [16]byte, v []float32) {
	i := bucketFor(id)
	bucket := maps.Clone(o.buckets[i])
	if bucket == nil {
		bucket = make(map[[16]byte][]float32)
	}
	old, ok := bucket[id]
	if !ok {
		o.size++
	}
	o.bytes += deltaBytes(v) - deltaBytes(old)
	bucket[id] = v
	o.buckets[i] = bucket
}

func (o *overlay) delete(id [16]byte) {
	i := bucketFor(id)
	v, ok := o.buckets[i][id]
	if !ok {
		return
	}
	bucket := maps.Clone(o.buckets[i])
	delete(bucket, id)
	o.buckets[i] = bucket
	o.size--
	o.bytes -= deltaBytes(v)
}

func deltaBytes(v []float32) int64 {
	if v == nil {
		return 0
	}
	return int64(len(v))*4 + 64
}

type view struct {
	graph      *GraphImage
	delta      overlay
	dim, count int
	sequence   uint64
	hold       *reservation
}

func rebuildThreshold(n int) int {
	return min(512, max(64, (n+19)/20))
}

func CosineSimilarity(a, b []float32) float32 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float32
	i := 0
	for ; i+3 < len(a); i += 4 {
		dot += a[i]*b[i] + a[i+1]*b[i+1] + a[i+2]*b[i+2] + a[i+3]*b[i+3]
		na += a[i]*a[i] + a[i+1]*a[i+1] + a[i+2]*a[i+2] + a[i+3]*a[i+3]
		nb += b[i]*b[i] + b[i+1]*b[i+1] + b[i+2]*b[i+2] + b[i+3]*b[i+3]
	}
	for ; i < len(a); i++ {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (float32(math.Sqrt(float64(na))) * float32(math.Sqrt(float64(nb))))
}
func maxConnections(layer int) int {
	if layer == 0 {
		return M0
	}
	return M
}

var ErrEntryWithoutVector = errors.New("hnsw: entry point has no vector; vector search unavailable for this vault until its graph is rebuilt")
