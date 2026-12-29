package upgrade

import (
	"bytes"
	"maps"
	"slices"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type memoryID = [16]byte
type legacyGraph map[memoryID]*legacyNode
type legacyNode struct {
	parents, children []memoryID
	member            codec.LineageMember
	head              *codec.LineageHead
	conflict          *codec.LineageConflict
}

func (g legacyGraph) add(pred, succ memoryID) {
	if g[pred] == nil {
		g[pred] = &legacyNode{}
	}
	if g[succ] == nil {
		g[succ] = &legacyNode{}
	}
	if !slices.Contains(g[pred].children, succ) {
		g[pred].children = append(g[pred].children, succ)
		g[succ].parents = append(g[succ].parents, pred)
	}
}

func compareIDs(a, b memoryID) int { return bytes.Compare(a[:], b[:]) }

func (g legacyGraph) resolve() {
	visited := make(map[memoryID]bool)
	for _, lid := range slices.SortedFunc(maps.Keys(g), compareIDs) {
		if visited[lid] {
			continue
		}
		component := []memoryID{lid}
		visited[lid] = true
		for i := 0; i < len(component); i++ {
			node := g[component[i]]
			for _, neighbors := range [][]memoryID{node.parents, node.children} {
				slices.SortFunc(neighbors, compareIDs)
				for _, next := range neighbors {
					if !visited[next] {
						visited[next] = true
						component = append(component, next)
					}
				}
			}
		}
		head := &codec.LineageHead{LineageID: lid, HeadRev: 1, MemberCount: uint64(len(component)), NextOrder: uint64(len(component))}
		g[lid].head = head
		remaining := make(map[memoryID]int)
		var order []memoryID
		for _, id := range component {
			n := g[id]
			remaining[id] = len(n.parents)
			if len(n.parents) == 0 {
				order = append(order, id)
			}
			if len(n.children) > 1 && g[lid].conflict == nil {
				g[lid].conflict = &codec.LineageConflict{Kind: codec.ConflictMultiSuccessorFork, LineageID: lid, ForkPointID: id, BranchIDs: n.children, Rev: 1}
			}
		}
		for i := 0; i < len(order); i++ {
			for _, next := range g[order[i]].children {
				remaining[next]--
				if remaining[next] == 0 {
					order = append(order, next)
				}
			}
		}
		if len(order) != len(component) {
			g[lid].conflict = &codec.LineageConflict{Kind: codec.ConflictCycle, LineageID: lid, Rev: 1}
			for _, id := range component {
				if remaining[id] != 0 {
					order = append(order, id)
				}
			}
		}
		if g[lid].conflict != nil {
			head.State = codec.LineageStateConflicted
		} else {
			head.CanonicalHead = order[len(order)-1]
		}
		for i, id := range order {
			g[id].member = codec.LineageMember{LineageID: lid, Order: uint64(i), MemberRev: 1}
		}
	}
}

func (n *legacyNode) write(out rowSink, s prefix.Scope, id memoryID) error {
	if err := out.at(prefix.LineageMemberKey(s, id))(codec.EncodeLineageMember(n.member)); err != nil {
		return err
	}
	if n.head == nil {
		return nil
	}
	if err := out.at(prefix.LineageHeadKey(s, id))(codec.EncodeLineageHead(*n.head)); err != nil {
		return err
	}
	if n.conflict != nil {
		return out.at(prefix.LineageConflictKey(s, id))(codec.EncodeLineageConflict(*n.conflict))
	}
	return nil
}
