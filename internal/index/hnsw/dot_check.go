//go:build arm64 && race

package hnsw

import (
	"runtime"
	"unsafe"
)

func checkRead(v []float32) {
	runtime.RaceReadRange(unsafe.Pointer(unsafe.SliceData(v)), len(v)*4)
}
