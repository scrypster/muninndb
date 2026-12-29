package calibration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type fixture struct {
	permit            chan struct{}
	target            Target
	policy            Policy
	heads             []Head
	mu                sync.Mutex
	saved             map[string]Snapshot
	public            []string
	queries, passages atomic.Int32
	query, passage    func(int) []float32
	block             chan struct{}
	failure           error
}

func (f *fixture) Heads(_ context.Context, _ Target) iter.Seq2[Head, error] {
	return func(yield func(Head, error) bool) {
		for _, head := range f.heads {
			if !yield(head, nil) {
				return
			}
		}
	}
}

func (f *fixture) Update(_ context.Context, t Target, apply func(Target, Policy, Snapshot) (Snapshot, bool)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	current := f.target
	current.Vault = t.Vault
	if next, ok := apply(current, f.policy, f.saved[t.Vault]); ok {
		f.saved[t.Vault] = next
	}
	return nil
}

func (f *fixture) batch(texts []string, fn func(int) []float32) ([][]float32, error) {
	if !slices.Equal(texts, f.public) {
		return nil, errors.New("provider received non-public texts")
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = fn(i)
	}
	return vectors, nil
}

func (f *fixture) AwaitPermit(ctx context.Context, _ Profile, _ uint64) error {
	if f.permit == nil {
		return ctx.Err()
	}
	select {
	case <-f.permit:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fixture) EmbedQueries(_ context.Context, _ Profile, _ uint64, texts []string) ([][]float32, error) {
	f.queries.Add(1)
	if f.failure != nil {
		return nil, f.failure
	}
	return f.batch(texts, f.query)
}

func (f *fixture) EmbedPassages(ctx context.Context, _ Profile, _ uint64, texts []string) ([][]float32, error) {
	f.passages.Add(1)
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.batch(texts, f.passage)
}

func setup(t *testing.T, lane Lane, n int) (*fixture, *Coordinator) {
	t.Helper()
	data, err := os.ReadFile("../../plugin/embed/anisotropy_corpus.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	corpus, err := LoadCorpus(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if corpus.SHA256() != sha256.Sum256(data) {
		t.Fatal("digest mismatch")
	}
	f := &fixture{target: Target{Vault: "a", Profile: Profile{SpaceID: [32]byte{1}, Dim: 2}, ProviderGen: 1, SampleRev: 1}, saved: make(map[string]Snapshot)}
	for line := range strings.Lines(string(data)) {
		var row struct{ Text string }
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		f.public = append(f.public, row.Text)
	}
	f.query = func(i int) []float32 {
		if i%2 == 0 {
			return []float32{3, 4}
		}
		return []float32{4, 3}
	}
	f.passage = func(int) []float32 { return []float32{0, 2} }
	for i := range n {
		f.heads = append(f.heads, f.head(i))
	}
	c, err := NewCoordinator(lane, f, f, corpus)
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *fixture) head(i int) Head {
	return Head{ID: strconv.Itoa(i), Active: true, Domain: "volcanology", Text: "Private EXCLUDER.", SpaceID: f.target.Profile.SpaceID, InputRev: 1, VectorRev: 1, Vector: []float32{5, 0}}
}

func (f *fixture) run(t *testing.T, c *Coordinator) Snapshot {
	t.Helper()
	if err := <-c.Schedule(t.Context(), f.target, f.policy); err != nil {
		t.Fatal(err)
	}
	return f.saved[f.target.Vault]
}

func TestOnlyCanonicalCorpusCanReachProvider(t *testing.T) {
	data, err := os.ReadFile("../../plugin/embed/anisotropy_corpus.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	altered := bytes.Replace(data, []byte("Basaltic"), []byte("modified"), 1)
	for _, bad := range [][]byte{altered, data[:len(data)/2], append(data, data...)} {
		if _, err := LoadCorpus(bytes.NewReader(bad)); err == nil {
			t.Fatal("accepted altered corpus")
		}
	}
}

func TestOneAsymmetricPriorAcrossVaults(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 0)
	f.query = func(i int) []float32 {
		if i < 8 {
			return []float32{3, 0}
		}
		return []float32{0, 4}
	}
	f.passage = func(i int) []float32 {
		if i < 8 {
			return []float32{2, 0}
		}
		return []float32{-2, 0}
	}
	synctest.Test(t, func(t *testing.T) {
		f.block = make(chan struct{})
		var jobs []<-chan error
		for i := range 200 {
			target := f.target
			target.Vault = strconv.Itoa(i)
			jobs = append(jobs, c.Schedule(t.Context(), target, Policy{}))
		}
		synctest.Wait()
		close(f.block)
		for _, done := range jobs {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
	})
	if f.queries.Load() != 1 || f.passages.Load() != 1 || len(f.saved) != 200 {
		t.Fatalf("query batches %d, passage batches %d, saved %d", f.queries.Load(), f.passages.Load(), len(f.saved))
	}
	for _, s := range f.saved {
		if s.Basis != ModelCorpusPrior || s.Stats.Pairs != 24320 || s.Stats.Domains != 20 || math.Abs(s.Stats.Mean+0.05) > 1e-12 || math.Abs(s.Stats.B-0.2333284313301438) > 1e-12 {
			t.Fatalf("prior %+v", s)
		}
	}
	f.policy.ModelCorpusPriorEnabled = new(false)
	if got := f.run(t, c); got.Basis != "" {
		t.Fatal("opt-out reused a cached prior")
	}
}

func TestMatureVaultDoesNotWaitForPrior(t *testing.T) {
	for _, advance := range []bool{false, true} {
		f, c := setup(t, CortexBackground, 63)
		for i := range 5 {
			h := f.head(100 + i)
			switch i {
			case 0:
				h.Active = false
			case 1:
				h.SpaceID[0]++
			case 2:
				h.VectorRev++
			case 3:
				h.Vector = []float32{0, 0}
			case 4:
				h.ID = "0"
			}
			f.heads = append(f.heads, h)
		}
		synctest.Test(t, func(t *testing.T) {
			f.block = make(chan struct{})
			cold := c.Schedule(t.Context(), f.target, f.policy)
			synctest.Wait()
			if f.passages.Load() != 1 {
				close(f.block)
				t.Fatal("expected 63 eligible heads")
			}
			if advance {
				f.target.SampleRev++
			}
			f.heads = append(f.heads, f.head(63))
			mature := c.Schedule(t.Context(), f.target, f.policy)
			synctest.Wait()
			before := f.saved["a"]
			close(f.block)
			for _, job := range []<-chan error{cold, mature} {
				if err := <-job; err != nil {
					t.Fatal(err)
				}
			}
			if before.Basis != VaultCalibrated || before.Stats.Heads != 64 || f.saved["a"] != before || f.queries.Load() != 1 {
				t.Fatalf("before release %+v, after %+v", before, f.saved["a"])
			}
		})
	}
}

func TestGenerationFence(t *testing.T) {
	f, c := setup(t, CortexBackground, 0)
	synctest.Test(t, func(t *testing.T) {
		f.block = make(chan struct{})
		done := c.Schedule(t.Context(), f.target, Policy{})
		synctest.Wait()
		f.target.ProviderGen++
		close(f.block)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(f.saved) != 0 {
			t.Fatal("late provider published")
		}
	})
}

func TestImportedSingleTopicUsesOnlyUnrelatedQueries(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 2000)
	base := f.query
	f.query = func(i int) []float32 {
		if i < 9 {
			return []float32{1, 0}
		}
		return base(i)
	}
	f.policy.ModelCorpusPriorEnabled = new(false)
	for i := range f.heads {
		f.heads[i].Vector[1] = float32(i%7) * 0.01
	}
	got := f.run(t, c)
	s := got.Stats
	if got.Basis != VaultCalibrated || s.Heads != 512 || s.Domains != 19 || s.Pairs != 512*151 || s.CIWidth <= 0 || s.CIWidth > 0.06 || math.Abs(s.B-0.83) > 0.01 || f.passages.Load() != 0 {
		t.Fatalf("single-topic calibration %+v", s)
	}
	slices.Reverse(f.heads)
	if other := f.run(t, c); other != got {
		t.Fatalf("sample depends on enumeration order: %+v vs %+v", other, got)
	}
}

func TestWideIntervalFallsBackOnlyWhenEnabled(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 64)
	f.query = func(i int) []float32 {
		if i < 80 {
			return []float32{0, 1}
		}
		return []float32{3, 4}
	}
	f.passage = func(int) []float32 { return []float32{1, 0} }
	f.policy.ModelCorpusPriorEnabled = new(false)
	if err := <-c.Schedule(t.Context(), f.target, f.policy); !errors.Is(err, ErrInconclusive) || f.passages.Load() != 0 {
		t.Fatalf("disabled fallback %v", err)
	}
	f.policy = Policy{}
	if got := f.run(t, c); got.Basis != ModelCorpusPrior || f.queries.Load() != 1 || f.passages.Load() != 1 {
		t.Fatalf("fallback %+v", got)
	}
}

func TestInsufficientDomainCoverage(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 64)
	f.policy.ModelCorpusPriorEnabled = new(false)
	for i := range f.heads {
		f.heads[i].Text = strings.Join(f.public[:80], " ")
	}
	if err := <-c.Schedule(t.Context(), f.target, f.policy); !errors.Is(err, ErrInconclusive) || len(f.saved) != 0 {
		t.Fatalf("narrow sample was published: %v", err)
	}
}

func TestInvalidProviderResultsStayUnavailable(t *testing.T) {
	for _, bad := range [][]float32{nil, {1}, {0, 0}, {float32(math.NaN()), 1}, {1, float32(math.Inf(1))}, {1, 0}} {
		for _, n := range []int{0, 64} {
			f, c := setup(t, StandaloneBackground, n)
			for i := range f.heads {
				f.heads[i].Vector = []float32{3, 4}
			}
			f.query = func(int) []float32 { return bad }
			if err := <-c.Schedule(t.Context(), f.target, Policy{}); err == nil || len(f.saved) > 0 {
				t.Errorf("accepted %v for %d heads", bad, n)
			}
		}
	}
	f, c := setup(t, StandaloneBackground, 64)
	f.failure = errors.New("provider paused")
	if err := <-c.Schedule(t.Context(), f.target, Policy{}); !errors.Is(err, f.failure) || f.queries.Load() != 1 || f.passages.Load() != 0 {
		t.Fatalf("provider failure %v", err)
	}
}

func TestOfflineAndOptOutDoNotProbe(t *testing.T) {
	for _, lane := range []Lane{Offline, 99, StandaloneBackground} {
		f, c := setup(t, lane, 0)
		if lane == StandaloneBackground {
			f.policy.ModelCorpusPriorEnabled = new(false)
		}
		f.run(t, c)
		if f.queries.Load()+f.passages.Load() != 0 || len(f.saved) != 0 {
			t.Fatal("unexpected calibration")
		}
	}
}

func TestNewGenerationCannotInheritOldProbe(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 0)
	synctest.Test(t, func(t *testing.T) {
		f.block = make(chan struct{})
		old := c.Schedule(t.Context(), f.target, Policy{})
		synctest.Wait()
		f.target.ProviderGen++
		f.query = func(i int) []float32 {
			if i%2 == 0 {
				return []float32{1, 0}
			}
			return []float32{4, 3}
		}
		next := c.Schedule(t.Context(), f.target, Policy{})
		synctest.Wait()
		close(f.block)
		for _, done := range []<-chan error{old, next} {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		got := f.saved["a"]
		if got.Target != f.target || math.Abs(got.Stats.B-0.69) > 1e-12 {
			t.Fatalf("published prior from previous provider generation: %+v", got)
		}
	})
}

func TestProviderPauseAndRecovery(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 0)
	synctest.Test(t, func(t *testing.T) {
		f.permit = make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		paused := c.Schedule(ctx, f.target, Policy{})
		synctest.Wait()
		cancel()
		if err := <-paused; !errors.Is(err, context.Canceled) || f.queries.Load() != 0 {
			t.Fatalf("provider called during pause: %v", err)
		}
		retry := c.Schedule(t.Context(), f.target, Policy{})
		synctest.Wait()
		close(f.permit)
		if err := <-retry; err != nil || f.saved["a"].Basis != ModelCorpusPrior {
			t.Fatalf("recovery: %v", err)
		}
	})
}

func TestRefreshCannotDemoteEstablishedFloor(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 64)
	established := f.run(t, c)
	if established.Basis != VaultCalibrated {
		t.Fatal(established)
	}
	f.target.SampleRev++
	for i := range f.heads {
		f.heads[i].Text = strings.Join(f.public[:80], " ")
	}
	if got := f.run(t, c); got != established || f.passages.Load() != 1 {
		t.Fatalf("inconclusive refresh replaced calibration: %+v", got)
	}
}

func TestSaveRequiresCurrentRevisionAndNeverRegresses(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 0)
	old := f.target
	f.target.SampleRev++
	if err := <-c.Schedule(t.Context(), old, Policy{}); err != nil || len(f.saved) != 0 {
		t.Fatalf("late result published: %v, %v", f.saved, err)
	}
	newer := f.run(t, c)
	f.target = old
	if got := f.run(t, c); got != newer {
		t.Fatalf("older sample replaced newer prior: %+v", got)
	}
}

func TestCanceledPriorLeaderDoesNotCancelSibling(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 0)
	synctest.Test(t, func(t *testing.T) {
		f.block = make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		leader := c.Schedule(ctx, f.target, Policy{})
		synctest.Wait()
		other := f.target
		other.Vault = "b"
		sibling := c.Schedule(t.Context(), other, Policy{})
		synctest.Wait()
		cancel()
		synctest.Wait()
		close(f.block)
		first, second := <-leader, <-sibling
		if !errors.Is(first, context.Canceled) || second != nil || len(f.saved) != 1 || f.saved["b"].Basis != ModelCorpusPrior {
			t.Fatalf("leader %v, sibling %v, saved %v", first, second, f.saved)
		}
	})
}

func TestMatureVaultsSharePublicQueries(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 64)
	synctest.Test(t, func(t *testing.T) {
		f.permit = make(chan struct{})
		var jobs []<-chan error
		for i := range 16 {
			target := f.target
			target.Vault = strconv.Itoa(i)
			jobs = append(jobs, c.Schedule(t.Context(), target, Policy{}))
		}
		synctest.Wait()
		close(f.permit)
		for _, done := range jobs {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		if f.queries.Load() != 1 || f.passages.Load() != 0 || len(f.saved) != len(jobs) {
			t.Fatalf("queries %d, passages %d, saved %d", f.queries.Load(), f.passages.Load(), len(f.saved))
		}
	})
}

func TestExcludedHeadsDoNotChangeBootstrap(t *testing.T) {
	f, c := setup(t, StandaloneBackground, 64)
	for i := range f.heads {
		f.heads[i].Vector[1] = float32(i%7) * 0.1
	}
	base := f.run(t, c)
	if base.Basis != VaultCalibrated || base.Stats.CIWidth == 0 {
		t.Fatalf("expected a measurable interval: %+v", base)
	}
	excluded := strings.Join(f.public, " ")
	for i := 64; i < 512; i++ {
		h := f.head(i)
		h.Text = excluded
		f.heads = append(f.heads, h)
	}
	f.target.Vault = "b"
	if got := f.run(t, c); got.Stats != base.Stats {
		t.Fatalf("excluded heads changed estimate: %+v vs %+v", got.Stats, base.Stats)
	}
}

func TestInterruptedProbeReleasesWaitersAndAllowsRetry(t *testing.T) {
	for _, interrupt := range []func(){runtime.Goexit, func() { panic("provider failure") }} {
		f, c := setup(t, StandaloneBackground, 0)
		synctest.Test(t, func(t *testing.T) {
			resume := make(chan struct{})
			query := f.query
			f.query = func(int) []float32 {
				<-resume
				interrupt()
				return nil
			}
			first := c.Schedule(t.Context(), f.target, Policy{})
			synctest.Wait()
			other := f.target
			other.Vault = "b"
			second := c.Schedule(t.Context(), other, Policy{})
			synctest.Wait()
			close(resume)
			synctest.Wait()
			for _, result := range []<-chan error{first, second} {
				select {
				case err := <-result:
					if err == nil {
						t.Error("interrupted probe reported success")
					}
				default:
					t.Fatal("interrupted probe stranded a waiter")
				}
			}
			f.query = query
			if got := f.run(t, c); got.Basis != ModelCorpusPrior {
				t.Fatal(got)
			}
		})
	}
}
