package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/lineage"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

func testSnapshotAuth(t *testing.T) SnapshotAuthenticator {
	t.Helper()
	auth, err := NewHMACSnapshotAuthenticator([]byte("test-cluster-snapshot-auth-key-32"))
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

func buildTestSnapshotManifest(
	datasetID, historyID [16]byte,
	term uint64,
	leaderID string,
	pos ReplicationPosition,
	proofs []codec.ReplicationChainProof,
	entries []KV,
	auth SnapshotAuthenticator,
) (SnapshotManifest, error) {
	sorted := make([]KV, len(entries))
	copy(sorted, entries)
	sort.Slice(sorted, func(i, j int) bool {
		return bytes.Compare(sorted[i].Key, sorted[j].Key) < 0
	})
	kvHasher := sha256.New()
	var totalBytes uint64
	for _, kv := range sorted {
		writeKVToHash(kvHasher, kv.Key, kv.Value)
		totalBytes += uint64(len(kv.Key)) + uint64(len(kv.Value))
	}
	var kvSum [32]byte
	kvHasher.Sum(kvSum[:0])

	sortedProofs := make([]codec.ReplicationChainProof, len(proofs))
	copy(sortedProofs, proofs)
	sort.Slice(sortedProofs, func(i, j int) bool {
		if sortedProofs[i].Seq != sortedProofs[j].Seq {
			return sortedProofs[i].Seq < sortedProofs[j].Seq
		}
		return sortedProofs[i].Term < sortedProofs[j].Term
	})
	proofHasher := sha256.New()
	var pBuf [snapshotProofFixedBytes]byte
	for _, p := range sortedProofs {
		encodeFixedProof(&pBuf, p)
		proofHasher.Write(pBuf[:])
	}
	var proofsSum [32]byte
	proofHasher.Sum(proofsSum[:0])

	m := SnapshotManifest{
		DatasetID:     datasetID,
		HistoryID:     historyID,
		Term:          term,
		LeaderID:      strings.Clone(leaderID),
		Position:      pos,
		EntryCount:    uint64(len(sorted)),
		TotalBytes:    totalBytes,
		ProofCount:    uint64(len(sortedProofs)),
		ContentDigest: computeSnapshotContentDigest(datasetID, historyID, pos, uint64(len(sorted)), totalBytes, kvSum),
		ProofsDigest:  computeSnapshotProofsDigest(datasetID, historyID, pos, uint64(len(sortedProofs)), proofsSum),
	}
	m.ManifestDigest = m.ComputeManifestDigest()
	if auth != nil {
		mac, err := auth.SignManifest(m)
		if err != nil {
			return SnapshotManifest{}, err
		}
		m.ManifestMAC = mac
	}
	return m, nil
}

func readSnapshotProofs(t *testing.T, snap *VerifiedSnapshot) []codec.ReplicationChainProof {
	t.Helper()
	it, err := snap.OpenProofIterator()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = it.Close() }()
	var out []codec.ReplicationChainProof
	for {
		p, ok, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		out = append(out, p)
	}
	return out
}

type testEnv struct {
	store   *Store
	clock   *policy.ManualClock
	vaultID [16]byte
	incID   [16]byte
	admin   policy.Grant
	full    policy.Grant
	read    policy.Grant
}

func newTestEnv(t *testing.T, optsOverride ...func(*Options)) *testEnv {
	t.Helper()
	clock := policy.NewManualClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).UnixNano())
	opts := Options{
		Path:             "mem-v2",
		FS:               vfs.NewMem(),
		Clock:            clock,
		GroupCommitDelay: -1,
	}
	for _, fn := range optsOverride {
		fn(&opts)
	}
	store, err := Open(opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	adminGrant, err := policy.IssueGrant(policy.GrantSpec{
		Principal: "admin",
		Mode:      policy.ModeAdmin,
		DatasetID: store.DatasetID(),
		OpClass:   policy.OpAdmin,
	})
	if err != nil {
		t.Fatalf("IssueGrant admin: %v", err)
	}
	prepVault, err := PrepareCreateVault("default", clock)
	if err != nil {
		t.Fatalf("PrepareCreateVault: %v", err)
	}
	cmt, err := store.Submit(context.Background(), adminGrant, prepVault)
	if err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	res := cmt.Result.(CreateVaultResult)

	fullGrant, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   "full-user",
		Mode:        policy.ModeFull,
		DatasetID:   store.DatasetID(),
		VaultID:     res.VaultID,
		Incarnation: res.IncarnationID,
		OpClass:     policy.OpMutate,
	})
	if err != nil {
		t.Fatalf("IssueGrant full: %v", err)
	}
	readGrant, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   "reader",
		Mode:        policy.ModeObserve,
		DatasetID:   store.DatasetID(),
		VaultID:     res.VaultID,
		Incarnation: res.IncarnationID,
		OpClass:     policy.OpRead,
		ReadOnly:    true,
	})
	if err != nil {
		t.Fatalf("IssueGrant read: %v", err)
	}
	adminVaultGrant, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   "admin",
		Mode:        policy.ModeAdmin,
		DatasetID:   store.DatasetID(),
		VaultID:     res.VaultID,
		Incarnation: res.IncarnationID,
		OpClass:     policy.OpAdmin,
	})
	if err != nil {
		t.Fatalf("IssueGrant admin vault: %v", err)
	}
	return &testEnv{
		store:   store,
		clock:   clock,
		vaultID: res.VaultID,
		incID:   res.IncarnationID,
		admin:   adminVaultGrant,
		full:    fullGrant,
		read:    readGrant,
	}
}

func (e *testEnv) rebindIncarnation(t *testing.T, incID [16]byte) {
	t.Helper()
	e.incID = incID
	var err error
	e.full, err = policy.IssueGrant(policy.GrantSpec{
		Principal:   "full-user",
		Mode:        policy.ModeFull,
		DatasetID:   e.store.DatasetID(),
		VaultID:     e.vaultID,
		Incarnation: incID,
		OpClass:     policy.OpMutate,
	})
	if err != nil {
		t.Fatalf("rebind full grant: %v", err)
	}
	e.read, err = policy.IssueGrant(policy.GrantSpec{
		Principal:   "reader",
		Mode:        policy.ModeObserve,
		DatasetID:   e.store.DatasetID(),
		VaultID:     e.vaultID,
		Incarnation: incID,
		OpClass:     policy.OpRead,
		ReadOnly:    true,
	})
	if err != nil {
		t.Fatalf("rebind read grant: %v", err)
	}
	e.admin, err = policy.IssueGrant(policy.GrantSpec{
		Principal:   "admin",
		Mode:        policy.ModeAdmin,
		DatasetID:   e.store.DatasetID(),
		VaultID:     e.vaultID,
		Incarnation: incID,
		OpClass:     policy.OpAdmin,
	})
	if err != nil {
		t.Fatalf("rebind admin grant: %v", err)
	}
}

func TestPolicyGrantCapabilitiesAndEnforcement(t *testing.T) {
	var revoked atomic.Bool
	env := newTestEnv(t, func(o *Options) {
		o.GrantVerifier = func(g policy.Grant, nowNs int64) error {
			if revoked.Load() {
				return policy.ErrPermissionDenied
			}
			return nil
		}
	})
	ctx := context.Background()

	var zeroGrant policy.Grant
	if zeroGrant.Valid() {
		t.Fatalf("zero Grant must never be valid")
	}
	if _, err := env.store.Pin(ctx, zeroGrant); !errors.Is(err, policy.ErrInvalidGrant) {
		t.Fatalf("Pin with zero Grant: got %v, want ErrInvalidGrant", err)
	}
	prep, err := PrepareRemember(RememberInput{Concept: "c", Content: "body"}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Submit(ctx, zeroGrant, prep); !errors.Is(err, policy.ErrInvalidGrant) {
		t.Fatalf("Submit with zero Grant: got %v, want ErrInvalidGrant", err)
	}

	if _, err := env.store.Submit(ctx, env.read, prep); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("Observe grant must be refused mutations, got %v", err)
	}

	appendGrant, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   "append-agent",
		Mode:        policy.ModeAppend,
		DatasetID:   env.store.DatasetID(),
		VaultID:     env.vaultID,
		Incarnation: env.incID,
		OpClass:     policy.OpAppend,
	})
	if err != nil {
		t.Fatal(err)
	}
	c1, err := env.store.Submit(ctx, appendGrant, prep)
	if err != nil {
		t.Fatalf("Append grant Remember failed: %v", err)
	}
	r1 := c1.Result.(RememberResult)

	prepTags, _ := PrepareUpdateTags(r1.ID, []string{"t1"})
	if _, err := env.store.Submit(ctx, appendGrant, prepTags); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("Append grant UpdateTags must be denied, got %v", err)
	}
	prepInlineSup, _ := PrepareRemember(RememberInput{
		Concept:      "c2",
		Content:      "body2",
		Associations: []InlineAssocInput{{TargetID: r1.ID, RelType: codec.RelSupersedes, Weight: 1.0}},
	}, env.clock)
	if _, err := env.store.Submit(ctx, appendGrant, prepInlineSup); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("COG-38/SEC-15: Append grant inline supersedes must be denied, got %v", err)
	}

	writeOnly, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   "writer-only",
		Mode:        policy.ModeWrite,
		DatasetID:   env.store.DatasetID(),
		VaultID:     env.vaultID,
		Incarnation: env.incID,
		OpClass:     policy.OpMutate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Pin(ctx, writeOnly); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("Write-only grant Pin must be denied, got %v", err)
	}

	expGrant, err := policy.IssueGrant(policy.GrantSpec{
		Principal:   "expiring",
		Mode:        policy.ModeFull,
		DatasetID:   env.store.DatasetID(),
		VaultID:     env.vaultID,
		Incarnation: env.incID,
		OpClass:     policy.OpMutate,
		HasExpiry:   true,
		ExpiresAtNs: env.clock.NowUnixNano() + int64(time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	env.clock.Advance(2 * time.Second)
	if _, err := env.store.Pin(ctx, expGrant); !errors.Is(err, policy.ErrGrantExpired) {
		t.Fatalf("expired grant Pin: got %v, want ErrGrantExpired", err)
	}

	revoked.Store(true)
	if _, err := env.store.Submit(ctx, env.full, prep); !errors.Is(err, policy.ErrPermissionDenied) {
		t.Fatalf("revoked grant Submit must fail, got %v", err)
	}
}

func TestCOG24TransactionalFTSZeroDriftAcross100Retags(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	var targetID [16]byte
	for i := 0; i < 30; i++ {
		concept := fmt.Sprintf("memory-concept-%d", i)
		content := fmt.Sprintf("ordinary background passage number %d about distributed systems", i)
		tags := []string{"pool:bg"}
		if i == 15 {
			concept = "quasar telemetry specification"
			content = "calibration protocol for xylophone interferometer detector array"
			tags = []string{"stage:alpha"}
		}
		prep, err := PrepareRemember(RememberInput{
			Concept: concept,
			Content: content,
			Tags:    tags,
		}, env.clock)
		if err != nil {
			t.Fatal(err)
		}
		cmt, err := env.store.Submit(ctx, env.full, prep)
		if err != nil {
			t.Fatal(err)
		}
		if i == 15 {
			targetID = cmt.Result.(RememberResult).ID
		}
	}

	measure := func() (float64, uint64, codec.FTSStats) {
		v, err := env.store.Pin(ctx, env.read)
		if err != nil {
			t.Fatal(err)
		}
		defer v.Close()
		hits, err := v.Keywords().Search("xylophone interferometer", 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) == 0 || hits[0].ID != targetID {
			t.Fatalf("target missing from FTS search: hits=%+v", hits)
		}
		df, ok, err := v.Keywords().TermDF("xylophone")
		if err != nil || !ok {
			t.Fatalf("TermDF(xylophone): (%d, %v, %v)", df, ok, err)
		}
		st, err := v.Keywords().Stats()
		if err != nil {
			t.Fatal(err)
		}
		return hits[0].Score, df, st
	}

	baseScore, baseDF, baseStats := measure()
	if baseDF != 1 || baseStats.TotalDocs != 30 {
		t.Fatalf("unexpected baseline: df=%d stats=%+v", baseDF, baseStats)
	}

	for iter := 1; iter <= 100; iter++ {
		tags := []string{"stage:beta"}
		if iter%2 == 0 {
			tags = []string{"stage:alpha"}
		}
		prep, err := PrepareUpdateTags(targetID, tags)
		if err != nil {
			t.Fatal(err)
		}
		cmt, err := env.store.Submit(ctx, env.full, prep)
		if err != nil {
			t.Fatalf("retag %d failed: %v", iter, err)
		}
		ur := cmt.Result.(UpdateTagsResult)
		if ur.BodyRev != 1 {
			t.Fatalf("UpdateTags must never rewrite BodyV2: BodyRev=%d", ur.BodyRev)
		}
		if iter == 1 {
			vOdd, err := env.store.Pin(ctx, env.read)
			if err != nil {
				t.Fatal(err)
			}
			betaHits, err := vOdd.Keywords().Search("beta", 10)
			if err != nil || len(betaHits) != 1 || betaHits[0].ID != targetID {
				vOdd.Close()
				t.Fatalf("iter 1: expected reindexed tag 'beta' to match target, got %+v (%v)", betaHits, err)
			}
			alphaHits, err := vOdd.Keywords().Search("alpha", 10)
			if err != nil || len(alphaHits) != 0 {
				vOdd.Close()
				t.Fatalf("iter 1: expected departed tag 'alpha' to disappear, got %+v (%v)", alphaHits, err)
			}
			if dfB, ok, err := vOdd.Keywords().TermDF("beta"); err != nil || !ok || dfB != 1 {
				vOdd.Close()
				t.Fatalf("iter 1: expected TermDF(beta)=1, got (%d, %v, %v)", dfB, ok, err)
			}
			if dfA, ok, err := vOdd.Keywords().TermDF("alpha"); err != nil || (ok && dfA > 0) {
				vOdd.Close()
				t.Fatalf("iter 1: expected TermDF(alpha)=0, got (%d, %v, %v)", dfA, ok, err)
			}
			vOdd.Close()
		}
		if iter == 2 {
			vEven, err := env.store.Pin(ctx, env.read)
			if err != nil {
				t.Fatal(err)
			}
			alphaHits, err := vEven.Keywords().Search("alpha", 10)
			if err != nil || len(alphaHits) != 1 || alphaHits[0].ID != targetID {
				vEven.Close()
				t.Fatalf("iter 2: expected reindexed tag 'alpha' to reappear, got %+v (%v)", alphaHits, err)
			}
			betaHits, err := vEven.Keywords().Search("beta", 10)
			if err != nil || len(betaHits) != 0 {
				vEven.Close()
				t.Fatalf("iter 2: expected departed tag 'beta' to disappear, got %+v (%v)", betaHits, err)
			}
			vEven.Close()
		}
		if iter == 2 || iter == 10 || iter == 50 || iter == 100 {
			score, df, st := measure()
			if df != baseDF {
				t.Fatalf("iter %d: DF drifted %d -> %d", iter, baseDF, df)
			}
			if st.TotalDocs != baseStats.TotalDocs || st.TotalTokenLen != baseStats.TotalTokenLen {
				t.Fatalf("iter %d: FTSStats drifted %+v -> %+v", iter, baseStats, st)
			}
			if math.Abs(score-baseScore) != 0 {
				t.Fatalf("iter %d: BM25 score drifted %.12f -> %.12f", iter, baseScore, score)
			}
		}
	}

	v, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if dfBeta, found, err := v.Keywords().TermDF("beta"); err != nil || (found && dfBeta > 0) {
		t.Fatalf("departed tag term 'beta' leaked DF=%d found=%v err=%v", dfBeta, found, err)
	}

	prepEv, err := PrepareEvolve(EvolveInput{
		TargetID:   targetID,
		NewConcept: "modernized sensor array",
		NewContent: "replaced old detector wording with laser gravimeter",
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Submit(ctx, env.full, prepEv); err != nil {
		t.Fatal(err)
	}
	prepRetagPred, _ := PrepareUpdateTags(targetID, []string{"stage:archived_history"})
	if _, err := env.store.Submit(ctx, env.full, prepRetagPred); err != nil {
		t.Fatal(err)
	}
	vAfter, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	defer vAfter.Close()
	live, shadows, err := vAfter.Keywords().SearchLive("xylophone interferometer", 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 0 || len(shadows) != 1 || shadows[0].ID != targetID {
		t.Fatalf("COG-19/COG-28: evolved predecessor postings must survive retag as shadow, got live=%+v shadows=%+v", live, shadows)
	}
}

func TestCOG13IdempotencyBeforeContentDedupAndBodyCacheSTO22(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	p1, err := PrepareRemember(RememberInput{
		OpID:           "op-idem-1",
		DedupByContent: true,
		Concept:        "alpha",
		Content:        "original content payload",
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	c1, err := env.store.Submit(ctx, env.full, p1)
	if err != nil {
		t.Fatal(err)
	}
	r1 := c1.Result.(RememberResult)

	pCompete, err := PrepareRemember(RememberInput{
		DedupByContent: true,
		Concept:        "drifted-concept",
		Content:        "completely drifted content payload",
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	cCompete, err := env.store.Submit(ctx, env.full, pCompete)
	if err != nil {
		t.Fatal(err)
	}
	competingID := cCompete.Result.(RememberResult).ID
	if competingID == r1.ID {
		t.Fatalf("expected distinct competing owner ID")
	}

	p2, err := PrepareRemember(RememberInput{
		OpID:           "op-idem-1",
		DedupByContent: true,
		Concept:        "drifted-concept",
		Content:        "completely drifted content payload",
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := env.store.Submit(ctx, env.full, p2)
	if err != nil {
		t.Fatal(err)
	}
	r2 := c2.Result.(RememberResult)
	if !r2.Idempotent || r2.DuplicateContent || r2.ID != r1.ID || r2.ID == competingID {
		t.Fatalf("COG-13 violated: expected idempotent hit for %x over competing %x, got %+v", r1.ID, competingID, r2)
	}

	roView, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	bodyRO, ok, err := roView.Memories().GetBody(r1.ID)
	if err != nil || !ok || bodyRO != "original content payload" {
		t.Fatalf("ReadOnly GetBody failed: (%q, %v, %v)", bodyRO, ok, err)
	}
	roView.Close()
	if env.store.bodyCache.Len() != 0 {
		t.Fatalf("COG-11 violated: ReadOnly read populated BodyCache (len=%d)", env.store.bodyCache.Len())
	}

	tBeforeEdit := env.clock.NowUnixNano()
	pUp1, err := PrepareRemember(RememberInput{
		UpsertKey: "doc-key",
		Concept:   "doc",
		Content:   "version-1",
		Trust:     codec.TrustUntrusted,
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	u1, err := env.store.Submit(ctx, env.full, pUp1)
	if err != nil {
		t.Fatal(err)
	}
	docID1 := u1.Result.(RememberResult).ID

	oldView, err := env.store.Pin(ctx, env.full)
	if err != nil {
		t.Fatal(err)
	}
	env.clock.Advance(time.Second)
	tAsOfV1 := tBeforeEdit + int64(500*time.Millisecond)
	pUp2, err := PrepareRemember(RememberInput{
		UpsertKey: "doc-key",
		Concept:   "doc",
		Content:   "version-2",
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	u2, err := env.store.Submit(ctx, env.full, pUp2)
	if err != nil {
		t.Fatal(err)
	}
	u2Res := u2.Result.(RememberResult)
	if !u2Res.UpsertUpdated || u2Res.ID == docID1 {
		t.Fatalf("P1-11/COG-37: changed upsert must create a new successor version, got %+v (old %x)", u2Res, docID1)
	}
	docID2 := u2Res.ID
	newView, err := env.store.Pin(ctx, env.full)
	if err != nil {
		t.Fatal(err)
	}

	h2, b2, ok2, err := newView.Memories().Get(docID2)
	if err != nil || !ok2 || b2 != "version-2" {
		t.Fatalf("newView expected version-2 on successor, got (%q, %v, %v)", b2, ok2, err)
	}
	if h2.Trust != codec.TrustUntrusted {
		t.Fatalf("P1-11/COG-37: omitted trust on changed upsert laundered trust to %d, want TrustUntrusted", h2.Trust)
	}
	asOfGate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: env.clock.NowUnixNano(), AsOfNs: &tAsOfV1}, nil)
	asOfRes, err := newView.Lineage().Resolve(asOfGate, docID1)
	if err != nil || asOfRes.ResolvedID != docID1 {
		t.Fatalf("P1-11/COG-37: as_of before edit must resolve to docID1, got %+v (%v)", asOfRes, err)
	}
	bAsOf, _, err := newView.Memories().GetBody(asOfRes.ResolvedID)
	if err != nil || bAsOf != "version-1" {
		t.Fatalf("P1-11/COG-37: as_of body must preserve version-1, got %q (%v)", bAsOf, err)
	}
	curGate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: env.clock.NowUnixNano()}, nil)
	curRes, err := newView.Lineage().Resolve(curGate, docID1)
	if err != nil || curRes.Status != lineage.ResolveSubstituted || curRes.ResolvedID != docID2 {
		t.Fatalf("current view must resolve docID1 -> docID2, got %+v (%v)", curRes, err)
	}
	bOld, _, err := oldView.Memories().GetBody(docID1)
	if err != nil || bOld != "version-1" {
		t.Fatalf("oldView expected version-1, got %q (%v)", bOld, err)
	}
	oldView.Close()
	newView.Close()

	kRev1 := bodyCacheKey{DatasetID: env.store.DatasetID(), IncarnationID: env.incID, EngramID: docID1, BodyRev: 1}
	kRev2 := bodyCacheKey{DatasetID: env.store.DatasetID(), IncarnationID: env.incID, EngramID: docID1, BodyRev: 2}
	env.store.bodyCache.Put(kRev2, "rev-2-body", false)
	env.store.bodyCache.Put(kRev1, "rev-1-body", false)
	if got, ok := env.store.bodyCache.Get(kRev2, false); !ok || got != "rev-2-body" {
		t.Fatalf("STO-22 violated: older BodyRev fill poisoned newer revision cache, got (%q, %v)", got, ok)
	}
}

func TestExactVaultCountsAndRetiredBitmapAcrossLifecycle(t *testing.T) {
	dir := t.TempDir()
	clock := policy.NewManualClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	store, err := Open(Options{Path: dir, Clock: clock, GroupCommitDelay: -1})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: store.DatasetID(), OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("counts", clock)
	vc, err := store.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	vid := vcRes.VaultID
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: store.DatasetID(), VaultID: vid, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	ids := make([][16]byte, 20)
	for i := range ids {
		p, _ := PrepareRemember(RememberInput{Concept: fmt.Sprintf("c-%d", i), Content: fmt.Sprintf("body-%d", i)}, clock)
		c, err := store.Submit(ctx, full, p)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = c.Result.(RememberResult).ID
	}

	for i := 0; i < 8; i++ {
		p, _ := PrepareSoftDelete(ids[i], nil)
		if _, err := store.Submit(ctx, full, p); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		p, _ := PrepareRestore(ids[i])
		if _, err := store.Submit(ctx, full, p); err != nil {
			t.Fatal(err)
		}
	}
	for i := 3; i < 5; i++ {
		p, _ := PrepareHardDelete(ids[i])
		if _, err := store.Submit(ctx, full, p); err != nil {
			t.Fatal(err)
		}
	}
	pHDActive, _ := PrepareHardDelete(ids[19])
	if _, err := store.Submit(ctx, full, pHDActive); err != nil {
		t.Fatal(err)
	}

	checkStats := func(st *Store) {
		v, err := st.Pin(ctx, full)
		if err != nil {
			t.Fatal(err)
		}
		defer v.Close()
		stats, err := v.Stats()
		if err != nil {
			t.Fatal(err)
		}
		if stats.Total != 17 || stats.Retired != 3 {
			t.Fatalf("expected Total=17 Retired=3, got %+v", stats)
		}
		for i, id := range ids {
			ret, err := v.Memories().IsRetired(id)
			if err != nil {
				t.Fatal(err)
			}
			wantRet := i >= 5 && i < 8
			if ret != wantRet {
				t.Fatalf("id[%d] IsRetired=%v, want %v", i, ret, wantRet)
			}
		}
	}
	checkStats(store)

	dsID := store.DatasetID()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(Options{Path: dir, Clock: clock, DatasetID: dsID, GroupCommitDelay: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	checkStats(reopened)
}

func TestCOG33CoOccurrenceExportClearVaultAndTimelineOrder(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	t3 := int64(3000)
	t1 := int64(1000)
	t2 := int64(2000)

	p3, _ := PrepareRemember(RememberInput{
		Concept:     "third",
		Content:     "mentions alpha and beta at t3",
		CreatedAtNs: &t3,
		Entities:    []InlineEntityInput{{Name: "Alpha", EntityType: "tech"}, {Name: "Beta", EntityType: "tech"}},
	}, env.clock)
	c3, err := env.store.Submit(ctx, env.full, p3)
	if err != nil {
		t.Fatal(err)
	}
	id3 := c3.Result.(RememberResult).ID

	p1, _ := PrepareRemember(RememberInput{
		Concept:     "first",
		Content:     "mentions alpha and gamma at t1",
		CreatedAtNs: &t1,
		Entities:    []InlineEntityInput{{Name: "alpha", EntityType: "tech"}, {Name: "gamma", EntityType: "tech"}},
	}, env.clock)
	c1, err := env.store.Submit(ctx, env.full, p1)
	if err != nil {
		t.Fatal(err)
	}
	id1 := c1.Result.(RememberResult).ID

	p2, _ := PrepareRemember(RememberInput{
		Concept:     "second",
		Content:     "mentions alpha at t2",
		CreatedAtNs: &t2,
		Entities:    []InlineEntityInput{{Name: "alpha", EntityType: "tech"}},
	}, env.clock)
	c2, err := env.store.Submit(ctx, env.full, p2)
	if err != nil {
		t.Fatal(err)
	}
	id2 := c2.Result.(RememberResult).ID

	pSoft, _ := PrepareSoftDelete(id2, nil)
	if _, err := env.store.Submit(ctx, env.full, pSoft); err != nil {
		t.Fatal(err)
	}
	pLease, _ := PrepareSetLease(id1, codec.AdvisoryLease{Owner: "agent-a", HeartbeatNs: env.clock.NowUnixNano(), TTLNs: int64(time.Minute)})
	if _, err := env.store.Submit(ctx, env.full, pLease); err != nil {
		t.Fatal(err)
	}

	v, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	tl, err := v.Entities().Timeline("alpha", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(tl) != 2 || tl[0].ID != id1 || tl[1].ID != id3 {
		t.Fatalf("EntityTimelineRev ordering/filter mismatch: got %+v, want [%x, %x]", tl, id1, id3)
	}

	exported, err := v.ExportAuthoritative(ctx)
	if err != nil {
		t.Fatal(err)
	}
	v.Close()

	var sawCoOccur bool
	for _, kv := range exported {
		if kv.Key[0] != prefix.VaultAuthoritative {
			t.Fatalf("ExportAuthoritative emitted non-0x50 key prefix 0x%02x", kv.Key[0])
		}
		if kv.Key[49] == prefix.KindAuthCoOccurrence {
			sawCoOccur = true
		}
	}
	if !sawCoOccur {
		t.Fatalf("COG-33: ExportAuthoritative must include authoritative CoOccurrence (0x50|X|0x14)")
	}

	pEv, _ := PrepareEvolve(EvolveInput{
		TargetID:        id1,
		NewConcept:      "first evolved off gamma",
		NewContent:      "moved away from gamma",
		ReplaceEntities: true,
		NewEntities:     []InlineEntityInput{{Name: "alpha", EntityType: "tech"}},
	}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pEv); err != nil {
		t.Fatal(err)
	}

	v2, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	allCo, err := v2.Entities().ListCoOccurrences("alpha")
	if err != nil {
		t.Fatal(err)
	}
	liveCo, err := v2.Entities().ListLiveCoOccurrences("alpha")
	if err != nil {
		t.Fatal(err)
	}
	v2.Close()
	if len(allCo) != 2 {
		t.Fatalf("authoritative capture-time co-occurrences must retain gamma & beta, got %+v", allCo)
	}
	if len(liveCo) != 1 || liveCo[0].Partner != "beta" {
		t.Fatalf("COG-33 live co-occurrence must filter unsupported gamma, got %+v", liveCo)
	}

	oldScope := prefix.Scope{DatasetID: env.store.DatasetID(), VaultID: env.vaultID, IncarnationID: env.incID}
	pClear := PrepareClearVault(env.clock)
	clrCmt, err := env.store.Submit(ctx, env.admin, pClear)
	if err != nil {
		t.Fatalf("ClearVault: %v", err)
	}
	clrRes := clrCmt.Result.(ClearVaultResult)
	if clrRes.NewIncarnationID == env.incID {
		t.Fatalf("ClearVault must allocate fresh incarnation ID")
	}

	for _, rng := range prefix.VaultClearRanges(oldScope) {
		it, err := env.store.db.NewIter(&pebble.IterOptions{LowerBound: rng.Lower, UpperBound: rng.Upper})
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for it.First(); it.Valid(); it.Next() {
			count++
		}
		it.Close()
		if count != 0 {
			t.Fatalf("ClearVault left %d orphan keys in range 0x%02x", count, rng.Lower[0])
		}
	}

	staleGrant, _ := policy.IssueGrant(policy.GrantSpec{
		Principal:   "stale",
		Mode:        policy.ModeFull,
		DatasetID:   env.store.DatasetID(),
		VaultID:     env.vaultID,
		Incarnation: env.incID,
		OpClass:     policy.OpRead,
	})
	if _, err := env.store.Pin(ctx, staleGrant); !errors.Is(err, ErrIncarnationMismatch) {
		t.Fatalf("stale incarnation grant must fail ErrIncarnationMismatch, got %v", err)
	}
}

func TestConditionalAtomicEnrichmentOnDeletedEngramZeroOrphans(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	p1, _ := PrepareRemember(RememberInput{Concept: "ephemeral", Content: "short lived note"}, env.clock)
	c1, err := env.store.Submit(ctx, env.full, p1)
	if err != nil {
		t.Fatal(err)
	}
	id := c1.Result.(RememberResult).ID

	v0, _ := env.store.Pin(ctx, env.read)
	h0, _, _ := v0.Memories().GetHeader(id)
	v0.Close()

	wrongTS := h0.UpdatedAtNs - 999
	pWrongCAS, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:                  id,
		Stage:               1,
		ExpectedUpdatedAtNs: &wrongTS,
		Entities:            []InlineEntityInput{{Name: "ghost_entity"}},
	})
	if _, err := env.store.Submit(ctx, env.full, pWrongCAS); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on stale expected_updated_at CAS, got %v", err)
	}

	pDel, _ := PrepareSoftDelete(id, nil)
	if _, err := env.store.Submit(ctx, env.full, pDel); err != nil {
		t.Fatal(err)
	}

	summary := "enriched summary"
	pEnrichDeleted, _ := PrepareApplyEnrichment(EnrichmentInput{
		ID:            id,
		Stage:         1,
		Summary:       &summary,
		Entities:      []InlineEntityInput{{Name: "orphan_a"}, {Name: "orphan_b"}},
		Relationships: []InlineRelationshipInput{{From: "orphan_a", Predicate: "uses", To: "orphan_b"}},
	})
	ec, err := env.store.Submit(ctx, env.full, pEnrichDeleted)
	if err != nil {
		t.Fatalf("enrichment on deleted engram must not error: %v", err)
	}
	er := ec.Result.(ApplyEnrichmentResult)
	if er.Applied || er.Outcome != "superseded_deleted" {
		t.Fatalf("expected superseded_deleted, got %+v", er)
	}

	v1, _ := env.store.Pin(ctx, env.read)
	defer v1.Close()
	if _, found, _ := v1.Entities().GetEntity("orphan_a"); found {
		t.Fatalf("orphan entity created for deleted engram")
	}
	if mentions, _ := v1.Entities().ListMentions(id); len(mentions) != 0 {
		t.Fatalf("orphan mentions created for deleted engram: %v", mentions)
	}
	if rels, _ := v1.Entities().ListRelationships(id); len(rels) != 0 {
		t.Fatalf("orphan relationships created for deleted engram: %v", rels)
	}
	if _, found, _ := v1.Memories().GetDigestState(id, 1, [32]byte{}); found {
		t.Fatalf("orphan DigestState created for deleted engram")
	}
}

func TestRelTypeCoexistenceVectorOracleAndCallerProtection(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	space := (codec.SpaceSpec{Provider: "local", Model: "test", Dim: 3}).SpaceID()

	pA, _ := PrepareRemember(RememberInput{
		Concept:   "vec-a",
		Content:   "first",
		SpaceID:   space,
		Embedding: []float32{1, 0, 0},
	}, env.clock)
	cA, err := env.store.Submit(ctx, env.full, pA)
	if err != nil {
		t.Fatal(err)
	}
	idA := cA.Result.(RememberResult).ID

	env.clock.Advance(time.Millisecond)
	pB, _ := PrepareRemember(RememberInput{
		Concept:   "vec-b",
		Content:   "second",
		SpaceID:   space,
		Embedding: []float32{0.8, 0.6, 0},
	}, env.clock)
	cB, err := env.store.Submit(ctx, env.full, pB)
	if err != nil {
		t.Fatal(err)
	}
	idB := cB.Result.(RememberResult).ID

	pL1, _ := PrepareLink(LinkInput{SourceID: idA, TargetID: idB, RelType: codec.RelContradicts, Weight: 1.0}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pL1); err != nil {
		t.Fatal(err)
	}
	pL2, _ := PrepareLink(LinkInput{SourceID: idA, TargetID: idB, RelType: codec.RelSupersedes, Weight: 1.0}, env.clock)
	if _, err := env.store.Submit(ctx, env.full, pL2); err != nil {
		t.Fatal(err)
	}

	pGenOverwrite, _ := PreparePutVector(idA, space, codec.Vector{
		InputRev: 1,
		Origin:   codec.VectorOriginGenerated,
		Dim:      3,
		Codec:    codec.VectorCodecRawFloat32,
		Float32:  []float32{0, 1, 0},
	}, PriorityMaintenance)
	if _, err := env.store.Submit(ctx, env.full, pGenOverwrite); !errors.Is(err, ErrCallerVectorProtected) {
		t.Fatalf("COG-14: generated vector must not overwrite caller vector, got %v", err)
	}

	pRetB, _ := PrepareSoftDelete(idB, nil)
	if _, err := env.store.Submit(ctx, env.full, pRetB); err != nil {
		t.Fatal(err)
	}

	v, _ := env.store.Pin(ctx, env.read)
	defer v.Close()
	if _, ok, _ := v.Relations().GetEdge(idA, codec.RelContradicts, idB); !ok {
		t.Fatalf("RelContradicts edge missing")
	}
	if _, ok, _ := v.Relations().GetEdge(idA, codec.RelSupersedes, idB); !ok {
		t.Fatalf("RelSupersedes edge missing")
	}
	neighborsB, err := v.Relations().GetRankingNeighbors(idB, 10)
	if err != nil || len(neighborsB) != 1 || neighborsB[0].TargetID != idA || neighborsB[0].Edge.RelType != codec.RelContradicts {
		t.Fatalf("COG-31: symmetric RelContradicts must appear in reverse ranking neighbors while directional RelSupersedes does not: %+v (%v)", neighborsB, err)
	}

	live, shadows, err := v.Vectors().ExactSearch(space, []float32{0.9, 0.4, 0}, 5, 5, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 || live[0].ID != idA || len(shadows) != 1 || shadows[0].ID != idB {
		t.Fatalf("ExactSearch retired separation failed: live=%+v shadows=%+v", live, shadows)
	}

	deltas, err := v.Vectors().ScanOrderedDeltas(space, 0)
	if err != nil || len(deltas) != 2 {
		t.Fatalf("expected 2 ordered vector deltas, got %+v (%v)", deltas, err)
	}
}

func TestLeaderReplicationFencingReplicaSinkAndUncertainCommitFence(t *testing.T) {
	clock := policy.NewManualClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	historyID := NewULIDAt(clock.NowUnixNano())
	datasetID := NewULIDAt(clock.NowUnixNano() + 1)

	var leaseAlive atomic.Bool
	leaseAlive.Store(true)

	auth := testSnapshotAuth(t)
	leader, err := Open(Options{
		Path:             "leader",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleLeader,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
			LeaseCheck: func(int64) bool {
				return leaseAlive.Load()
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer leader.Close()

	follower, err := Open(Options{
		Path:             "follower",
		FS:               vfs.NewMem(),
		Clock:            clock,
		DatasetID:        datasetID,
		HistoryID:        historyID,
		SnapshotAuth:     auth,
		GroupCommitDelay: -1,
		InitialRole: RoleFence{
			Role:              RoleFollower,
			LeaderID:          "cortex-1",
			Term:              1,
			HistoryID:         historyID,
			LeaseValidUntilNs: clock.MonotonicNano() + int64(time.Hour),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()

	ctx := context.Background()
	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: datasetID, OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("replicated", clock)
	vc, err := leader.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	vid := vcRes.VaultID
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: datasetID, VaultID: vid, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	olderSnap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer olderSnap.Close()

	pr, _ := PrepareRemember(RememberInput{Concept: "replicated-fact", Content: "nebula protocol replicated atomically"}, clock)
	rc, err := leader.Submit(ctx, full, pr)
	if err != nil {
		t.Fatal(err)
	}
	memID := rc.Result.(RememberResult).ID

	if _, err := follower.Submit(ctx, full, pr); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("follower must reject client write with ErrNotLeader, got %v", err)
	}

	peerGrant, err := policy.IssuePeerGrant("cortex-1", 1, historyID, clock.MonotonicNano()+int64(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for seq := uint64(1); seq <= 2; seq++ {
		entry, found, err := leader.ReplicationEntry(seq)
		if err != nil || !found {
			t.Fatalf("leader ReplicationEntry(%d): (%v, %v)", seq, found, err)
		}
		if _, err := follower.Apply(ctx, peerGrant, entry); err != nil {
			t.Fatalf("follower Apply(%d): %v", seq, err)
		}
	}

	fv, err := follower.Pin(ctx, full)
	if err != nil {
		t.Fatalf("follower Pin: %v", err)
	}
	hits, err := fv.Keywords().Search("nebula protocol", 5)
	if err != nil || len(hits) != 1 || hits[0].ID != memID {
		t.Fatalf("replicated FTS search on follower failed: hits=%+v err=%v", hits, err)
	}
	fv.Close()

	prExtra, _ := PrepareRemember(RememberInput{Concept: "post-recovery", Content: "post recovery entry"}, clock)
	if _, err := leader.Submit(ctx, full, prExtra); err != nil {
		t.Fatal(err)
	}
	entry3, found3, err := leader.ReplicationEntry(3)
	if err != nil || !found3 {
		t.Fatalf("leader ReplicationEntry(3): (%v, %v)", found3, err)
	}

	if err := follower.SetReplicationHalt(ctx, codec.ReplHalt{Reason: "diverged", LocalSeq: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := follower.Apply(ctx, peerGrant, entry3); !errors.Is(err, ErrReplicationHalted) {
		t.Fatalf("STO-27: halted follower must reject Apply, got %v", err)
	}

	if err := leader.SetReplicationHalt(ctx, codec.ReplHalt{Reason: "local-halt"}); err != nil {
		t.Fatal(err)
	}
	snap, err := leader.ExportSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	snapIter, err := snap.OpenIterator()
	if err != nil {
		t.Fatal(err)
	}
	var snapEntries []KV
	for {
		kv, ok, err := snapIter.Next()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if len(kv.Key) >= 2 && kv.Key[0] == prefix.Replication && kv.Key[1] == prefix.KindReplHalt {
			t.Fatalf("STO-27 violation: ExportSnapshot shipped repl_halt")
		}
		snapEntries = append(snapEntries, kv)
	}
	_ = snapIter.Close()

	snapManifest := snap.Manifest()
	snapProofs := readSnapshotProofs(t, snap)

	if err := follower.InstallSnapshot(ctx, peerGrant, olderSnap); !errors.Is(err, ErrReplicationSequence) {
		t.Fatalf("P1-4: older snapshot without RecoveryGrant must fail ErrReplicationSequence, got %v", err)
	}

	wrongDS := NewULIDAt(clock.NowUnixNano() + 99)
	wrongDSEntries := make([]KV, 0, len(snapEntries))
	for _, kv := range snapEntries {
		kCopy := append([]byte(nil), kv.Key...)
		switch kCopy[0] {
		case prefix.DatasetGlobal:
			copy(kCopy[2:18], wrongDS[:])
		default:
			copy(kCopy[1:17], wrongDS[:])
		}
		wrongDSEntries = append(wrongDSEntries, KV{Key: kCopy, Value: kv.Value})
	}
	wrongDSManifest, err := buildTestSnapshotManifest(wrongDS, historyID, snapManifest.Term, snapManifest.LeaderID, snapManifest.Position, snapProofs, wrongDSEntries, auth)
	if err != nil {
		t.Fatal(err)
	}
	wrongDSSnap, err := StageSnapshot(ctx, wrongDSManifest, NewSliceSnapshotIterator(wrongDSEntries), NewSliceProofIterator(snapProofs), auth, vfs.NewMem(), "wrong-ds")
	if err != nil {
		t.Fatal(err)
	}
	defer wrongDSSnap.Close()
	if err := follower.InstallSnapshot(ctx, peerGrant, wrongDSSnap); !errors.Is(err, ErrReplicationDigest) {
		t.Fatalf("P1-4: wrong dataset snapshot without RecoveryGrant must fail ErrReplicationDigest, got %v", err)
	}

	unprovenManifest, err := buildTestSnapshotManifest(datasetID, historyID, snapManifest.Term, snapManifest.LeaderID, snapManifest.Position, nil, snapEntries, auth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StageSnapshot(ctx, unprovenManifest, NewSliceSnapshotIterator(snapEntries), nil, auth, vfs.NewMem(), "unproven"); !errors.Is(err, ErrReplicationDigest) {
		t.Fatalf("P1-4: snapshot without prefix continuity proof must fail ErrReplicationDigest, got %v", err)
	}

	if err := follower.InstallSnapshot(ctx, peerGrant, snap); err != nil {
		t.Fatalf("InstallSnapshot with valid prefix proof: %v", err)
	}
	if _, err := follower.Apply(ctx, peerGrant, entry3); !errors.Is(err, ErrReplicationHalted) {
		t.Fatalf("P1-4: normal InstallSnapshot must preserve repl_halt, got %v", err)
	}

	recoveryGrant, err := policy.IssueRecoveryGrant(policy.RecoveryGrantSpec{
		Operator:         "local-operator",
		HistoryID:        historyID,
		TargetDatasetID:  snapManifest.DatasetID,
		TargetSeq:        snapManifest.Position.Seq,
		TargetDigest:     snapManifest.Position.Digest,
		ContentDigest:    snapManifest.ContentDigest,
		ProofsDigest:     snapManifest.ProofsDigest,
		ManifestDigest:   snapManifest.ManifestDigest,
		ClearHalt:        true,
		ValidUntilMonoNs: clock.MonotonicNano() + int64(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := follower.InstallRecoverySnapshot(ctx, peerGrant, recoveryGrant, snap); err != nil {
		t.Fatalf("authorized recovery InstallRecoverySnapshot: %v", err)
	}
	if _, err := follower.Apply(ctx, peerGrant, entry3); err != nil {
		t.Fatalf("P1-4/P2-2: Apply after authorized recovery InstallRecoverySnapshot (idempotent seq 3) failed: %v", err)
	}

	leaseAlive.Store(false)
	prBlocked, _ := PrepareRemember(RememberInput{Concept: "fenced", Content: "must fail"}, clock)
	if _, err := leader.Submit(ctx, full, prBlocked); !errors.Is(err, ErrReplicationHalted) && !errors.Is(err, ErrNotLeader) {
		t.Fatalf("halted/expired leader must reject write, got %v", err)
	}

	var failSync atomic.Bool
	faultFS := &failWriteFS{FS: vfs.NewMem(), fail: &failSync}
	faultStore, err := Open(Options{Path: "fault", FS: faultFS, Clock: clock, GroupCommitDelay: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = faultStore.Close() }()
	fa, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: faultStore.DatasetID(), OpClass: policy.OpAdmin})
	fpv, _ := PrepareCreateVault("fault", clock)
	fvc, err := faultStore.Submit(ctx, fa, fpv)
	if err != nil {
		t.Fatal(err)
	}
	fvcRes := fvc.Result.(CreateVaultResult)
	ffull, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: faultStore.DatasetID(), VaultID: fvcRes.VaultID, Incarnation: fvcRes.IncarnationID, OpClass: policy.OpMutate})

	failSync.Store(true)
	fp, _ := PrepareRemember(RememberInput{Concept: "boom", Content: "should fence"}, clock)
	if _, err := faultStore.Submit(ctx, ffull, fp); !errors.Is(err, ErrStoreFenced) {
		t.Fatalf("uncertain commit error must fence store, got %v", err)
	}
	if !faultStore.Fenced() {
		t.Fatalf("store must remain fenced after commit failure")
	}
	if _, err := faultStore.Pin(ctx, ffull); !errors.Is(err, ErrStoreFenced) {
		t.Fatalf("Pin on fenced store must fail closed, got %v", err)
	}
}

func TestAdmissionQueueBackpressureAndFairMaintenance(t *testing.T) {
	q := newAdmissionQueue(Options{
		QueueMaxEnvelopes:     4,
		QueueMaxBytes:         1024,
		MaxSingleCommandBytes: 512,
		GroupCommitDelay:      -1,
		GroupCommitMaxReqs:    1,
	})
	defer q.Close()

	oversized := &writeEnvelope{kind: envClientCommand, bytes: 600, done: make(chan envelopeResult, 1)}
	if err := q.Enqueue(oversized); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}

	v1 := [16]byte{1}
	v2 := [16]byte{2}
	for i := 0; i < 4; i++ {
		env := &writeEnvelope{kind: envClientCommand, vaultID: v1, bytes: 64, done: make(chan envelopeResult, 1)}
		if err := q.Enqueue(env); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	extra := &writeEnvelope{kind: envClientCommand, vaultID: v2, bytes: 64, done: make(chan envelopeResult, 1)}
	if err := q.Enqueue(extra); !errors.Is(err, ErrOverloaded) {
		t.Fatalf("expected ErrOverloaded when queue full, got %v", err)
	}

	q2 := newAdmissionQueue(Options{
		QueueMaxEnvelopes:  64,
		QueueMaxBytes:      64 * 1024,
		GroupCommitDelay:   -1,
		GroupCommitMaxReqs: 1,
	})
	defer q2.Close()
	for i := 0; i < 20; i++ {
		_ = q2.Enqueue(&writeEnvelope{kind: envClientCommand, vaultID: v1, priority: PriorityInteractive, bytes: 16, done: make(chan envelopeResult, 1)})
	}
	_ = q2.Enqueue(&writeEnvelope{kind: envClientCommand, vaultID: v2, priority: PriorityMaintenance, bytes: 16, done: make(chan envelopeResult, 1)})

	sawMaintAt := -1
	for turn := 1; turn <= 16; turn++ {
		batch, ok := q2.PopBatch(context.Background())
		if !ok || len(batch) != 1 {
			t.Fatalf("turn %d pop failed", turn)
		}
		if batch[0].priority == PriorityMaintenance {
			sawMaintAt = turn
			break
		}
	}
	if sawMaintAt < 1 || sawMaintAt > DefaultMaintenanceInterval {
		t.Fatalf("expected maintenance turn within first %d turns, got %d", DefaultMaintenanceInterval, sawMaintAt)
	}
}

func TestRetiredBitmapMultiPageBoundary4150(t *testing.T) {
	env := newTestEnv(t, func(o *Options) {
		o.GroupCommitDelay = 100 * time.Microsecond
		o.GroupCommitMaxReqs = 64
	})
	ctx := context.Background()

	const total = 4150
	ids := make([][16]byte, total)
	const workers = 16
	var wg sync.WaitGroup
	perWorker := total / workers
	for w := 0; w < workers; w++ {
		start := w * perWorker
		end := start + perWorker
		if w == workers-1 {
			end = total
		}
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			for i := lo; i < hi; i++ {
				prep, err := PrepareRemember(RememberInput{
					Concept: fmt.Sprintf("mp-%d", i),
					Content: "page boundary check",
				}, env.clock)
				if err != nil {
					t.Errorf("prepare %d: %v", i, err)
					return
				}
				cmt, err := env.store.Submit(ctx, env.full, prep)
				if err != nil {
					t.Errorf("submit %d: %v", i, err)
					return
				}
				ids[i] = cmt.Result.(RememberResult).ID
			}
		}(start, end)
	}
	wg.Wait()

	retireIndices := []int{0, 63, 64, 4095, 4096, 4097, total - 1}
	for _, idx := range retireIndices {
		p, _ := PrepareSoftDelete(ids[idx], nil)
		if _, err := env.store.Submit(ctx, env.full, p); err != nil {
			t.Fatalf("soft delete %d: %v", idx, err)
		}
	}

	v, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	st, err := v.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != total || st.Retired != uint64(len(retireIndices)) {
		t.Fatalf("expected Total=%d Retired=%d, got %+v", total, len(retireIndices), st)
	}
	retSet := make(map[int]bool, len(retireIndices))
	for _, idx := range retireIndices {
		retSet[idx] = true
	}
	for _, idx := range []int{0, 1, 63, 64, 65, 4094, 4095, 4096, 4097, 4098, total - 1} {
		got, err := v.Memories().IsRetired(ids[idx])
		if err != nil {
			t.Fatalf("IsRetired(%d): %v", idx, err)
		}
		if got != retSet[idx] {
			t.Fatalf("idx %d IsRetired=%v, want %v", idx, got, retSet[idx])
		}
	}
}

func TestLocalSyncedWriteACKLatency(t *testing.T) {
	dir := t.TempDir()
	rawDir := t.TempDir()
	clock := policy.NewSystemClock()

	rawDB, err := pebble.Open(rawDir, &pebble.Options{Logger: &storeFenceSink{}})
	if err != nil {
		t.Fatal(err)
	}
	const n = 50
	rawLat := make([]time.Duration, n)
	for i := 0; i < n; i++ {
		k := []byte(fmt.Sprintf("k-%04d", i))
		v := []byte("baseline-pebble-sync-value")
		start := time.Now()
		if err := rawDB.Set(k, v, pebble.Sync); err != nil {
			t.Fatal(err)
		}
		rawLat[i] = time.Since(start)
	}
	_ = rawDB.Close()
	sort.Slice(rawLat, func(i, j int) bool { return rawLat[i] < rawLat[j] })

	store, err := Open(Options{
		Path:             dir,
		Clock:            clock,
		GroupCommitDelay: DefaultGroupCommitDelay,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ctx := context.Background()
	admin, _ := policy.IssueGrant(policy.GrantSpec{Principal: "admin", Mode: policy.ModeAdmin, DatasetID: store.DatasetID(), OpClass: policy.OpAdmin})
	pv, _ := PrepareCreateVault("bench", clock)
	vc, err := store.Submit(ctx, admin, pv)
	if err != nil {
		t.Fatal(err)
	}
	vcRes := vc.Result.(CreateVaultResult)
	vid := vcRes.VaultID
	full, _ := policy.IssueGrant(policy.GrantSpec{Principal: "u", Mode: policy.ModeFull, DatasetID: store.DatasetID(), VaultID: vid, Incarnation: vcRes.IncarnationID, OpClass: policy.OpMutate})

	latencies := make([]time.Duration, n)
	for i := 0; i < n; i++ {
		prep, err := PrepareRemember(RememberInput{
			Concept: fmt.Sprintf("latency-sample-%d", i),
			Content: fmt.Sprintf("synced pebble write measurement payload number %d with several searchable keywords", i),
			Tags:    []string{"bench:ack"},
		}, clock)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := store.Submit(ctx, full, prep); err != nil {
			t.Fatalf("write %d failed: %v", i, err)
		}
		latencies[i] = time.Since(start)
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })

	const conc = 16
	preps := make([]*PreparedRemember, conc)
	for i := 0; i < conc; i++ {
		preps[i], _ = PrepareRemember(RememberInput{
			Concept: fmt.Sprintf("group-commit-%d", i),
			Content: "concurrent group commit latency measurement payload",
		}, clock)
	}
	gateCh := make(chan struct{})
	var readyWG, wg sync.WaitGroup
	readyWG.Add(conc)
	concLat := make([]time.Duration, conc)
	for i := 0; i < conc; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			readyWG.Done()
			<-gateCh
			start := time.Now()
			if _, err := store.Submit(ctx, full, preps[idx]); err != nil {
				t.Errorf("concurrent write %d: %v", idx, err)
			}
			concLat[idx] = time.Since(start)
		}(i)
	}
	readyWG.Wait()
	close(gateCh)
	wg.Wait()
	sort.Slice(concLat, func(i, j int) bool { return concLat[i] < concLat[j] })

	memEnv := newTestEnv(t)
	memLat := make([]time.Duration, n)
	for i := 0; i < n; i++ {
		prep, _ := PrepareRemember(RememberInput{
			Concept: fmt.Sprintf("mem-sample-%d", i),
			Content: fmt.Sprintf("in-memory vfs pipeline overhead measurement number %d with searchable tokens", i),
			Tags:    []string{"bench:mem"},
		}, memEnv.clock)
		start := time.Now()
		if _, err := memEnv.store.Submit(ctx, memEnv.full, prep); err != nil {
			t.Fatalf("mem write %d: %v", i, err)
		}
		memLat[i] = time.Since(start)
	}
	sort.Slice(memLat, func(i, j int) bool { return memLat[i] < memLat[j] })

	t.Logf("local synced write ACK latency (%s/%s, N=%d): raw pebble.Sync disk p50=%v p95=%v | v2 Store disk (groupDelay=%v) p50=%v p95=%v | v2 Store concurrent group-commit (N=%d) p50=%v p95=%v | v2 Store MemFS pipeline p50=%v p95=%v",
		runtime.GOOS, runtime.GOARCH, n,
		rawLat[n/2], rawLat[(n*95)/100],
		DefaultGroupCommitDelay, latencies[n/2], latencies[(n*95)/100],
		conc, concLat[conc/2], concLat[(conc*95)/100],
		memLat[n/2], memLat[(n*95)/100])
}

func TestDeepLineageAndResolveForkEndToEndThroughStorage(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	p0, _ := PrepareRemember(RememberInput{Concept: "version-0", Content: "initial fact"}, env.clock)
	c0, err := env.store.Submit(ctx, env.full, p0)
	if err != nil {
		t.Fatal(err)
	}
	v0 := c0.Result.(RememberResult).ID
	cur := v0

	const chainDepth = 200
	for i := 1; i <= chainDepth; i++ {
		env.clock.Advance(time.Millisecond)
		pe, err := PrepareEvolve(EvolveInput{
			TargetID:   cur,
			NewConcept: fmt.Sprintf("version-%d", i),
			NewContent: fmt.Sprintf("updated fact iteration %d", i),
		}, env.clock)
		if err != nil {
			t.Fatal(err)
		}
		ce, err := env.store.Submit(ctx, env.full, pe)
		if err != nil {
			t.Fatalf("evolve %d: %v", i, err)
		}
		cur = ce.Result.(EvolveResult).SuccessorID
	}

	view, err := env.store.Pin(ctx, env.read)
	if err != nil {
		t.Fatal(err)
	}
	gate := lineage.NewVisibilityGate(lineage.ViewPolicy{NowNs: env.clock.NowUnixNano()}, nil)
	res, err := view.Lineage().Resolve(gate, v0)
	view.Close()
	if err != nil {
		t.Fatalf("Resolve(v0): %v", err)
	}
	if res.Status != lineage.ResolveSubstituted || res.ResolvedID != cur {
		t.Fatalf("expected O(1) resolve to %x, got %+v", cur, res)
	}
	if res.LineageReads > 2 {
		t.Fatalf("expected O(1) lineage reads <= 2, got %d", res.LineageReads)
	}

	pStale, _ := PrepareEvolve(EvolveInput{
		TargetID:   v0,
		NewConcept: "stale-edit",
		NewContent: "stale attempt",
	}, env.clock)
	_, err = env.store.Submit(ctx, env.full, pStale)
	var supErr *lineage.SupersededError
	if !errors.As(err, &supErr) || !supErr.HeadNamed || supErr.HeadID != cur {
		t.Fatalf("stale evolve through storage expected named head %x, got %v", cur, err)
	}

	pLeaseHead, _ := PrepareSetLease(cur, codec.AdvisoryLease{
		Owner:       "foreign-worker",
		HeartbeatNs: env.clock.NowUnixNano(),
		TTLNs:       int64(time.Minute),
	})
	if _, err := env.store.Submit(ctx, env.full, pLeaseHead); err != nil {
		t.Fatal(err)
	}
	pStaleHidden, _ := PrepareEvolve(EvolveInput{
		TargetID:   v0,
		NewConcept: "stale-edit-2",
		NewContent: "stale attempt while head leased",
		ViewPolicy: &lineage.ViewPolicy{NowNs: env.clock.NowUnixNano(), CallerOwner: "me"},
	}, env.clock)
	_, err = env.store.Submit(ctx, env.full, pStaleHidden)
	if !errors.As(err, &supErr) || supErr.HeadNamed || supErr.HeadID != ([16]byte{}) {
		t.Fatalf("#548 through storage: leased head leaked: %+v (%v)", supErr, err)
	}

	pA, _ := PrepareRemember(RememberInput{Concept: "fork-root", Content: "root"}, env.clock)
	pB, _ := PrepareRemember(RememberInput{Concept: "fork-b", Content: "branch b"}, env.clock)
	pC, _ := PrepareRemember(RememberInput{Concept: "fork-c", Content: "branch c"}, env.clock)
	cA, _ := env.store.Submit(ctx, env.full, pA)
	cB, _ := env.store.Submit(ctx, env.full, pB)
	cC, _ := env.store.Submit(ctx, env.full, pC)
	idA := cA.Result.(RememberResult).ID
	idB := cB.Result.(RememberResult).ID
	idC := cC.Result.(RememberResult).ID

	forkLID := NewULIDAt(env.clock.NowUnixNano())
	seed, err := PrepareSeedLegacyConflict(
		forkLID,
		codec.LineageConflict{
			Kind:        codec.ConflictMultiSuccessorFork,
			ForkPointID: idA,
			BranchIDs:   [][16]byte{idB, idC},
		},
		[]codec.SupersedeDecl{
			{PredID: idA, SuccID: idB, Kind: codec.SupersedeKindEvolve},
			{PredID: idA, SuccID: idC, Kind: codec.SupersedeKindEvolve},
		},
		[][16]byte{idA, idB, idC},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Submit(ctx, env.admin, seed); err != nil {
		t.Fatalf("SeedLegacyConflict: %v", err)
	}

	vFork, _ := env.store.Pin(ctx, env.read)
	ambRes, err := vFork.Lineage().Resolve(gate, idA)
	vFork.Close()
	if err != nil || ambRes.Status != lineage.ResolveAbstained || ambRes.AbstainedReason != "ambiguous_version" {
		t.Fatalf("expected ambiguous_version abstention, got %+v (%v)", ambRes, err)
	}

	pResolve, err := PrepareResolveFork(lineage.ResolveForkRequest{
		LineageID:       forkLID,
		ExpectedRev:     1,
		Action:          lineage.ResolveForkRetireOther,
		KeepBranchID:    idB,
		RetireBranchIDs: [][16]byte{idC},
	}, env.clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Submit(ctx, env.full, pResolve); err != nil {
		t.Fatalf("ResolveFork retire_other: %v", err)
	}

	vResolved, _ := env.store.Pin(ctx, env.read)
	defer vResolved.Close()
	fixedRes, err := vResolved.Lineage().Resolve(gate, idA)
	if err != nil || fixedRes.Status != lineage.ResolveSubstituted || fixedRes.ResolvedID != idB {
		t.Fatalf("expected resolved lineage to substitute idB, got %+v (%v)", fixedRes, err)
	}
	if retC, err := vResolved.Memories().IsRetired(idC); err != nil || !retC {
		t.Fatalf("retired branch C must be marked retired in bitmap: (%v, %v)", retC, err)
	}
	if _, ok, _ := vResolved.Relations().GetEdge(idA, codec.RelRelatesTo, idC); ok {
		t.Fatalf("ResolveFork must never fabricate RelRelatesTo edges")
	}
}

type failWriteFS struct {
	vfs.FS
	fail *atomic.Bool
}

func (f *failWriteFS) Create(name string) (vfs.File, error) {
	file, err := f.FS.Create(name)
	if err != nil {
		return nil, err
	}
	return &failWriteFile{File: file, fail: f.fail}, nil
}

func (f *failWriteFS) ReuseForWrite(oldname, newname string) (vfs.File, error) {
	file, err := f.FS.ReuseForWrite(oldname, newname)
	if err != nil {
		return nil, err
	}
	return &failWriteFile{File: file, fail: f.fail}, nil
}

type failWriteFile struct {
	vfs.File
	fail *atomic.Bool
}

func (f *failWriteFile) Write(p []byte) (int, error) {
	if f.fail.Load() {
		return 0, errors.New("injected write fault")
	}
	return f.File.Write(p)
}

func (f *failWriteFile) Sync() error {
	if f.fail.Load() {
		return errors.New("injected sync fault")
	}
	return f.File.Sync()
}

func (f *failWriteFile) SyncData() error {
	if f.fail.Load() {
		return errors.New("injected syncdata fault")
	}
	return f.File.SyncData()
}

func (f *failWriteFile) SyncTo(length int64) (bool, error) {
	if f.fail.Load() {
		return false, errors.New("injected syncto fault")
	}
	return f.File.SyncTo(length)
}
