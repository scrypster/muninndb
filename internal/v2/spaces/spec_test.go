package spaces

import (
	"math"
	"testing"
)

func spec() SpaceSpec {
	return SpaceSpec{Provider: "local", EndpointID: "bundled", Model: "model", Revision: "v1", Dim: 2, Pooling: "cls", QueryPrefix: "ab", PassagePrefix: "c", Truncation: "256", Normalization: "l2", Quantization: "int8"}
}

func TestSpaceIdentity(t *testing.T) {
	seen := make(map[SpaceID]bool)
	for _, change := range []func(*SpaceSpec){
		func(*SpaceSpec) {},
		func(s *SpaceSpec) { s.Provider = "remote" },
		func(s *SpaceSpec) { s.EndpointID = "other" },
		func(s *SpaceSpec) { s.Model = "different" },
		func(s *SpaceSpec) { s.Revision = "v2" },
		func(s *SpaceSpec) { s.Dim = 2560 },
		func(s *SpaceSpec) { s.Pooling = "mean" },
		func(s *SpaceSpec) { s.QueryPrefix = "a" },
		func(s *SpaceSpec) { s.PassagePrefix = "bc" },
		func(s *SpaceSpec) { s.QueryPrefix = "a"; s.PassagePrefix = "bc" },
		func(s *SpaceSpec) { s.Truncation = "512" },
		func(s *SpaceSpec) { s.Normalization = "none" },
		func(s *SpaceSpec) { s.Quantization = "float32" },
	} {
		s := spec()
		change(&s)
		id, err := s.ID()
		if err != nil || len(id) != 32 || seen[id] || id == (SpaceID{}) {
			t.Fatalf("invalid or duplicate id for %+v: %v", s, err)
		}
		seen[id] = true
	}
	for _, endpoint := range []string{"", "https://user@example.com", "model?key=secret", "opaque#token"} {
		s := spec()
		s.EndpointID = endpoint
		if _, err := s.ID(); err == nil {
			t.Fatal("accepted raw endpoint")
		}
	}
}

func TestVectorBounds(t *testing.T) {
	for _, dim := range []int{1, 2560, 65535} {
		values := make([]float32, dim)
		values[dim-1] = math.MaxFloat32
		if err := ValidateVector(dim, values); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := VectorBytes(2560, 651); err != nil || n != 6666240 {
		t.Fatalf("size %d, %v", n, err)
	}
	for _, args := range [][2]int{{0, 1}, {65536, 1}, {1, -1}, {2560, math.MaxInt}} {
		if _, err := VectorBytes(args[0], args[1]); err == nil {
			t.Fatalf("accepted allocation %v", args)
		}
	}
	for _, v := range [][]float32{nil, {1}, {0, 0}, {1, float32(math.NaN())}, {float32(math.Inf(1)), 1}} {
		if err := ValidateVector(2, v); err == nil {
			t.Fatalf("accepted %v", v)
		}
	}
}
