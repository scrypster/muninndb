package cognitive

import (
	"context"
	"log/slog"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

const transitionPassInterval = 30 * time.Second

// TransitionEvent records the sequential relationship between two activations.
// Previous contains engram IDs from the prior activation; Current contains
// engram IDs from the activation that just completed. The worker generates
// all (prev[i] → curr[j]) transition pairs.
type TransitionEvent struct {
	Recorder *storage.TransitionRecorder
	Previous []storage.ULID
	Current  []storage.ULID
}

type TransitionWorker struct {
	*Worker[TransitionEvent]
	cancel context.CancelFunc
	done   chan struct{}
}

func NewTransitionWorker(ctx context.Context) *TransitionWorker {
	ctx, cancel := context.WithCancel(ctx)
	tw := &TransitionWorker{cancel: cancel, done: make(chan struct{})}
	tw.Worker = NewWorker(5000, 200, transitionPassInterval, processTransitions)
	go func() {
		defer close(tw.done)
		defer cancel()
		_ = tw.Worker.Run(ctx)
	}()
	return tw
}

func (tw *TransitionWorker) Run(ctx context.Context) {
	select {
	case <-ctx.Done():
		tw.Stop()
	case <-tw.done:
	}
}

func (tw *TransitionWorker) Stop() {
	tw.cancel()
	<-tw.done
}

func processTransitions(_ context.Context, batch []TransitionEvent) error {
	// Aggregate all (src → dst) pairs across the batch to minimize
	// cache operations. Each event generates len(prev) × len(curr) pairs.
	type transKey struct {
		recorder *storage.TransitionRecorder
		src, dst storage.ULID
	}
	counts := make(map[transKey]uint32)

	for _, ev := range batch {
		for _, prev := range ev.Previous {
			for _, curr := range ev.Current {
				if prev == curr {
					continue
				}
				counts[transKey{recorder: ev.Recorder, src: prev, dst: curr}]++
			}
		}
	}

	if len(counts) == 0 {
		return nil
	}

	for k, n := range counts {
		k.recorder.IncrBy(k.src, k.dst, n)
	}

	slog.Debug("transition: processed batch",
		"events", len(batch),
		"unique_pairs", len(counts))

	return nil
}
