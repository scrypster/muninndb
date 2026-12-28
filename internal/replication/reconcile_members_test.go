package replication

import "testing"

// #516 part 2: cluster-info shows joined lobes as synthetic seed-<addr> entries
// with role "unknown" because the member list comes from the MSP peer set and is
// never reconciled with the join-handshake identities. reconcileMembers replaces
// a seed placeholder with the real joined member (node-id, role, last seq) when
// their addresses match.
func TestReconcileMembers_ReplacesSeedPlaceholders(t *testing.T) {
	base := []NodeInfo{
		{NodeID: "cortex", Addr: "cortex:8479", Role: RolePrimary},
		{NodeID: "seed-lobe1:8479", Addr: "lobe1:8479", Role: RoleUnknown},
		{NodeID: "seed-lobe2:8479", Addr: "lobe2:8479", Role: RoleUnknown},
	}
	joined := []NodeInfo{
		{NodeID: "lobe1", Addr: "lobe1:8479", Role: RoleReplica, LastSeq: 5},
		{NodeID: "lobe2", Addr: "lobe2:8479", Role: RoleReplica, LastSeq: 3},
	}

	got := reconcileMembers(base, joined)

	if len(got) != 3 {
		t.Fatalf("expected 3 members, got %d", len(got))
	}
	byAddr := make(map[string]NodeInfo, len(got))
	for _, m := range got {
		byAddr[m.Addr] = m
	}
	if m := byAddr["cortex:8479"]; m.NodeID != "cortex" || m.Role != RolePrimary {
		t.Errorf("cortex entry altered: %+v", m)
	}
	if m := byAddr["lobe1:8479"]; m.NodeID != "lobe1" || m.Role != RoleReplica || m.LastSeq != 5 {
		t.Errorf("lobe1 not reconciled to real identity: %+v", m)
	}
	if m := byAddr["lobe2:8479"]; m.NodeID != "lobe2" || m.Role != RoleReplica || m.LastSeq != 3 {
		t.Errorf("lobe2 not reconciled to real identity: %+v", m)
	}
}

// A joined member with no matching MSP peer is still included.
func TestReconcileMembers_IncludesUnmatchedJoined(t *testing.T) {
	base := []NodeInfo{{NodeID: "cortex", Addr: "cortex:8479", Role: RolePrimary}}
	joined := []NodeInfo{{NodeID: "lobe9", Addr: "lobe9:8479", Role: RoleReplica, LastSeq: 1}}

	got := reconcileMembers(base, joined)

	if len(got) != 2 {
		t.Fatalf("expected 2 members, got %d", len(got))
	}
	found := false
	for _, m := range got {
		if m.NodeID == "lobe9" && m.Role == RoleReplica {
			found = true
		}
	}
	if !found {
		t.Error("unmatched joined member lobe9 missing from reconciled list")
	}
}

func TestClusterReportsLocalPositionThroughPromotion(t *testing.T) {
	coord, _ := newTestCoordinator(t, "replica")
	asFollower(coord)
	const seq = uint64(1<<53 + 1)
	if err := coord.applier.Apply(ReplicationEntry{Seq: seq, Op: OpSet, Key: []byte("marker"), Value: []byte("caught up")}); err != nil {
		t.Fatal(err)
	}
	coord.UpdateReplicaSeq(coord.cfg.NodeID, 17)
	coord.msp.AddPeer("peer", "127.0.0.1:9002", RoleReplica)
	coord.UpdateReplicaSeq("peer", 23)
	check := func(want uint64) {
		t.Helper()
		members := coord.ReconciledMembers()
		for _, self := range []NodeInfo{coord.KnownNodes()[0], members[0]} {
			if self.NodeID != coord.cfg.NodeID || self.LastSeq != want {
				t.Errorf("local %s position = %d, want %d", self.NodeID, self.LastSeq, want)
			}
		}
		if len(members) != 2 || members[1].LastSeq != 23 {
			t.Fatalf("missing peer acknowledgement: %+v", members)
		}
	}
	check(seq)
	if err := coord.Election().StartElection(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := coord.repLog.Append(OpSet, []byte("next"), []byte("after promotion")); err != nil {
		t.Fatal(err)
	}
	check(seq + 1)
	coord.handleDemotion(causeClaim)
	check(seq)
}
