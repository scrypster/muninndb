//go:build arm64

package hnsw

//go:noescape
func dotBlocks(a, b *float32, n int) float32

func dot(a, b []float32) float32 {
	if len(a) > 0 {
		_ = b[len(a)-1]
	}
	n := len(a) &^ 7
	var sum float32
	if n != 0 {
		checkRead(a[:n])
		checkRead(b[:n])
		sum = dotBlocks(&a[0], &b[0], n)
	}
	for i := n; i < len(a); i++ {
		sum += a[i] * b[i]
	}
	return sum
}
