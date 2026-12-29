package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func domainSubmit(t *testing.T, s *Store, g policy.Grant) func(Prepared, error) Commit {
	t.Helper()
	return func(p Prepared, err error) Commit {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		c, err := s.Submit(t.Context(), g, p)
		if err != nil {
			t.Fatalf("%T: %v", p, err)
		}
		return c
	}
}

func domainPin(t *testing.T, s *Store, g policy.Grant) View {
	t.Helper()
	v, err := s.Pin(t.Context(), g)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	return v
}

func domainGrant(t *testing.T, s *Store, name string) policy.Grant {
	t.Helper()
	id, inc, _ := s.LookupVault(name)
	g, err := policy.IssueGrant(policy.GrantSpec{Mode: policy.ModeAdmin, OpClass: policy.OpAdmin, DatasetID: s.DatasetID(), VaultID: id, Incarnation: inc})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func seedDomain(t *testing.T, s *Store, g policy.Grant, clock policy.Clock) {
	t.Helper()
	submit := domainSubmit(t, s, g)
	a, b, event := [16]byte{1}, [16]byte{2}, [16]byte{3}
	at := time.Unix(2000000000, 0).UTC()
	submit(PreparePutAdminUser(codec.AdminUser{Username: "operator", PassHash: []byte("digest")}))
	submit(PreparePutAPIKey(codec.APIKey{ID: "access", Vault: "default", Mode: "append", KeyHash: [32]byte{1}}))
	submit(PreparePutCapability(codec.Capability{ID: "access", Vault: "default", Mode: "observe", KeyHash: [32]byte{1}, Origin: "workflow", ExpiresAt: &at}))
	submit(PreparePutVaultConfig(codec.VaultConfig{VaultID: g.VaultID(), Name: "default", Public: true, Plasticity: &codec.PlasticityConfig{Preset: "working"}}))
	for _, id := range [][16]byte{a, b} {
		submit(PrepareRemember(RememberInput{ID: id, Concept: "example", Content: "body", Tags: []string{"topic:apple"}, CreatedBy: "writer"}, clock))
	}
	submit(PrepareTouchAccess(a, clock.NowUnixNano(), 2))
	relevance := float32(.9)
	submit(PrepareUpdateMeta(MetaUpdate{ID: a, Relevance: &relevance}))
	submit(PrepareUpsertEntity(InlineEntityInput{Name: "topic", EntityType: "concept", Confidence: 1}))
	submit(PrepareLinkEntity(a, InlineEntityInput{Name: "topic"}))
	submit(PrepareUpsertRelationship(a, InlineRelationshipInput{From: "topic", To: "detail", Predicate: "contains"}))
	submit(PrepareUpdateAssocWeights([]AssocWeightUpdate{{AssociationKey: AssociationKey{Src: a, Dst: b}, Weight: .7, CountDelta: 3}}))
	submit(PreparePutContradiction(codec.Contradiction{A: b, B: a, DetectedAtNs: 7}))
	submit(PreparePutPASTransition(codec.PASTransition{Src: a, Dst: b, Count: 5}))
	submit(PreparePutOrdinal(codec.Ordinal{ParentID: a, ChildID: b, Ordinal: 7}))
	submit(PreparePutEpisode(codec.Episode{ID: event, Title: "session"}))
	submit(PreparePutEpisodeFrame(codec.EpisodeFrame{EpisodeID: event, EngramID: b, Note: "first"}))
	submit(PreparePutCoherence(codec.Coherence{Counters: [7]int64{8}}))
	submit(PreparePutVaultWeights(codec.VaultWeights{UpdateCount: 99}))
	submit(PreparePutDreamState(codec.DreamState{EngramsAtDream: 42}))
	submit(PreparePutRecallEvent(RecallEventInput{
		Event:          &codec.RecallEvent{ID: event, Context: []string{"query"}},
		ReadOnlyHeader: &codec.RecallReadOnlyHeader{EventID: event, At: 3},
		Label:          &codec.RecallLabel{EventID: event, EngramID: a, Polarity: 1},
		DayMarker:      &codec.RecallDayMarker{DayID: b, EngramID: a, Posts: 7},
	}))
	submit(PreparePutProspectiveIntent(codec.ProspectiveIntent{ID: a, Cue: "date"}))
	job := codec.WorkJob{Stage: 1, EngramID: a, InputRev: 1, DueAtNs: 2}
	submit(PreparePutWorkJob(job))
	job.DueAtNs = 5
	submit(PreparePutWorkJob(job))
}

func verifyDomain(t *testing.T, v View, name string) {
	t.Helper()
	a, b, event := [16]byte{1}, [16]byte{2}, [16]byte{3}
	if rows, err := v.ListVaults(); err != nil || len(rows) != 1 || rows[0].Name != name {
		t.Fatal(rows, err)
	}
	if u, ok, err := v.GetAdminUser("operator"); err != nil || !ok || string(u.PassHash) != "digest" {
		t.Fatal(u, err)
	}
	if rows, err := v.ListAdminUsers(); err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if c, ok, err := v.GetAPIKey("access"); err != nil || !ok || c.Mode != "append" || c.Vault != name {
		t.Fatal(c, err)
	}
	if c, ok, err := v.GetCapability("access"); err != nil || !ok || c.Mode != "observe" || c.Origin != "workflow" || c.Vault != name {
		t.Fatal(c, err)
	}
	if rows, err := v.ListAPIKeys(name); err != nil || len(rows) != 1 || rows[0].Mode != "append" {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListCapabilities(name); err != nil || len(rows) != 1 || rows[0].ExpiresAt == nil {
		t.Fatal(rows, err)
	}
	if c, ok, err := v.GetVaultConfig(name); err != nil || !ok || !c.Public || c.Name != name || c.Plasticity.Preset != "working" {
		t.Fatal(c, err)
	}
	if h, ok, err := v.Memories().GetHeader(a); err != nil || !ok || h.AccessCount != 2 || h.Relevance != .9 {
		t.Fatal(h, err)
	}
	if rows, err := v.GetRelationshipsForEntity(prefix.EntityNameHash("topic"), 1); err != nil || len(rows) != 1 || rows[0].To != "detail" {
		t.Fatal(rows, err)
	}
	if rows, err := v.GetReverseAssociations(b, 1); err != nil || len(rows) != 1 || rows[0].Edge.CoActivationCount != 3 {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListContradictions(1); err != nil || len(rows) != 1 || rows[0].A != a || rows[0].B != b {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListPASTransitions(1); err != nil || len(rows) != 1 || rows[0].Count != 5 {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListOrdinals(a); err != nil || len(rows) != 1 || rows[0].Ordinal != 7 {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListEpisodes(1); err != nil || len(rows) != 1 || rows[0].Title != "session" {
		t.Fatal(rows, err)
	}
	if e, ok, err := v.GetEpisode(event); err != nil || !ok || e.FrameCount != 1 {
		t.Fatal(e, err)
	}
	if rows, err := v.ListEpisodeFrames(event); err != nil || len(rows) != 1 || rows[0].EngramID != b {
		t.Fatal(rows, err)
	}
	if c, ok, err := v.GetCoherence(); err != nil || !ok || c.Counters[0] != 8 {
		t.Fatal(c, err)
	}
	if w, ok, err := v.GetVaultWeights(); err != nil || !ok || w.UpdateCount != 99 {
		t.Fatal(w, err)
	}
	if d, ok, err := v.GetDreamState(); err != nil || !ok || d.EngramsAtDream != 42 {
		t.Fatal(d, err)
	}
	if rows, err := v.ListRecallEvents(1); err != nil || len(rows) != 1 || rows[0].ID != event {
		t.Fatal(rows, err)
	}
	if h, ok, err := v.GetRecallReadOnlyHeader(event); err != nil || !ok || h.At != 3 {
		t.Fatal(h, err)
	}
	if l, ok, err := v.GetRecallLabel(event, a, [8]byte{}); err != nil || !ok || l.Polarity != 1 {
		t.Fatal(l, err)
	}
	if d, ok, err := v.GetRecallDayMarker(b, a, [8]byte{}); err != nil || !ok || d.Posts != 7 {
		t.Fatal(d, err)
	}
	if rows, err := v.ListProspectiveIntents(1); err != nil || len(rows) != 1 || rows[0].Cue != "date" {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListWorkJobs(5, 1); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListWorkJobs(6, 1); err != nil || len(rows) != 1 || rows[0].DueAtNs != 5 {
		t.Fatal(rows, err)
	}
}

func TestDomainAdminAndPrivateState(t *testing.T) {
	e := newTestEnv(t)
	s := e.store
	seedDomain(t, s, e.admin, e.clock)
	before := domainPin(t, s, e.admin)
	submit := domainSubmit(t, s, e.admin)
	submit(PrepareRenameVault("default", "renamed"))
	verifyDomain(t, before, "default")
	if _, _, ok := s.LookupVault("default"); ok {
		t.Fatal("retained old registration")
	}
	if id, inc, ok := s.LookupVault("renamed"); !ok || id != e.vaultID || inc != e.incID {
		t.Fatal(id, inc, ok)
	}
	after := domainPin(t, s, e.admin)
	verifyDomain(t, after, "renamed")
	submit(PrepareCreateVault("other", e.clock))
	for _, tc := range []struct {
		from, to string
		want     error
	}{{"renamed", "other", ErrVaultExists}, {"missing", "unused", ErrVaultNotFound}} {
		p, err := PrepareRenameVault(tc.from, tc.to)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.Submit(t.Context(), e.admin, p); !errors.Is(err, tc.want) {
			t.Fatal(err)
		}
	}
	submit(PreparePutAPIKey(codec.APIKey{ID: "access", Vault: "renamed", Mode: "full", KeyHash: [32]byte{2}}))
	rotated := domainPin(t, s, e.admin)
	if _, ok, err := rotated.GetAPIKeyByHash([32]byte{1}); ok || err != nil {
		t.Fatal("retained rotated key", err)
	}
	if _, ok, err := rotated.GetCapabilityByHash([32]byte{1}); !ok || err != nil {
		t.Fatal("removed capability", err)
	}
	submit(PrepareDeleteAPIKey("access"))
	submit(PrepareDeleteCapability("access"))
	submit(PrepareDeleteVaultConfig(), nil)
	submit(PrepareDeleteAdminUser("operator"))
	a, b := [16]byte{1}, [16]byte{2}
	submit(PrepareDeleteContradiction(b, a))
	submit(PrepareDeleteEpisode([16]byte{3}))
	submit(PrepareDeleteWorkJob(codec.WorkJob{Stage: 1, EngramID: a, InputRev: 1}))
	submit(PrepareDeleteProspectiveIntent("date", a))
	v := domainPin(t, s, e.admin)
	if rows, err := v.ListAPIKeys("renamed"); err != nil || len(rows) > 0 {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListCapabilities("renamed"); err != nil || len(rows) > 0 {
		t.Fatal(rows, err)
	}
	if _, ok, err := v.GetVaultConfig("renamed"); ok || err != nil {
		t.Fatal(err)
	}
	if rows, err := v.ListAdminUsers(); err != nil || len(rows) > 0 {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListContradictions(0); err != nil || len(rows) > 0 {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListEpisodeFrames([16]byte{3}); err != nil || len(rows) > 0 {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListEpisodes(0); err != nil || len(rows) > 0 {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListWorkJobs(100, 0); err != nil || len(rows) > 0 {
		t.Fatal(rows, err)
	}
	if rows, err := v.ListProspectiveIntents(0); err != nil || len(rows) > 0 {
		t.Fatal(rows, err)
	}
	verifyDomain(t, after, "renamed")
}

func TestDomainGrants(t *testing.T) {
	e := newTestEnv(t)
	admin, err := PreparePutAdminUser(codec.AdminUser{Username: "operator", PassHash: []byte{1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.store.Submit(t.Context(), e.full, admin); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatal(err)
	}
	v := domainPin(t, e.store, e.full)
	if _, _, err := v.GetAdminUser("operator"); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatal(err)
	}
	health, err := PrepareSetProviderHealth(codec.ProviderHealth{BackendID: [32]byte{2}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.store.Submit(t.Context(), e.full, health); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatal(err)
	}
	dream, err := PreparePutDreamState(codec.DreamState{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.store.Submit(t.Context(), e.read, dream); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatal(err)
	}
	global := domainGrant(t, e.store, "")
	domainSubmit(t, e.store, global)(admin, nil)
	if _, ok, err := domainPin(t, e.store, global).GetAdminUser("operator"); !ok || err != nil {
		t.Fatal(err)
	}
	domainSubmit(t, e.store, e.admin)(PrepareClearVault(e.clock), nil)
	if _, err = e.store.Submit(t.Context(), e.admin, health); !errors.Is(err, ErrIncarnationMismatch) {
		t.Fatal(err)
	}
}

func TestRenamedVaultCannotBeAliasedByCreateReplay(t *testing.T) {
	e := newTestEnv(t)
	submit := domainSubmit(t, e.store, e.admin)
	create, err := PrepareCreateVault("sample", e.clock)
	submit(create, err)
	grant := domainGrant(t, e.store, "sample")
	domainSubmit(t, e.store, grant)(PrepareRenameVault("sample", "target"))
	if _, err = e.store.Submit(t.Context(), e.admin, create); !errors.Is(err, ErrVaultExists) {
		t.Fatal(err)
	}
	if _, _, ok := e.store.LookupVault("sample"); ok {
		t.Fatal("second registration for renamed vault")
	}
}
