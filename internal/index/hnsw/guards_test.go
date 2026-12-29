package hnsw

import "testing"

func TestGuard_EnsureNavigableEndsIslandsAndOrphans(t *testing.T) {
	c := makeCorpus("uniform", 16, 200, 21)
	var ws [8]byte
	copy(ws[:], "GNAVIG01")
	g := buildCorpus(t, c, ws)
	var members []uint32
	for i := range g.ids {
		if uint32(i) != g.entry {
			members = append(members, uint32(i))
		}
	}
	for i, id := range members[:12] {
		g.set(id, 0, []uint32{members[(i+1)%12]})
	}
	orphan := members[150]
	for i := range g.ids {
		adj := g.neighbors(uint32(i), 0)
		keep := adj[:0]
		for _, j := range adj {
			if j != orphan {
				keep = append(keep, j)
			}
		}
		g.set(uint32(i), 0, keep)
	}
	if out, in := g.disconnected(); out == 0 || in == 0 {
		t.Fatal("expected island and orphan")
	}
	b := builder{g: g}
	before := g.escapes
	b.ensureNavigable()
	if added := g.escapes - before; added > 2 {
		t.Fatalf("added %d edges to repair one island and one orphan", added)
	}
	if out, in := g.disconnected(); out+in != 0 {
		t.Fatalf("unreachable %d, closed %d", out, in)
	}
	for i := range g.ids {
		if len(g.neighbors(uint32(i), 0)) > M0 {
			t.Fatal("degree exceeds M0")
		}
	}
}
