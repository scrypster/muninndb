package runtime

import (
	"context"

	"github.com/scrypster/muninndb/internal/v2/calibration"
	"github.com/scrypster/muninndb/internal/v2/policy"
)

type pausedCalibrationStore struct {
	calibration.Store
	ready chan<- chan struct{}
}

func (s pausedCalibrationStore) Update(ctx context.Context, target calibration.Target, apply func(calibration.Target, calibration.Policy, calibration.Snapshot) (calibration.Snapshot, bool)) error {
	resume := make(chan struct{})
	select {
	case s.ready <- resume:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-resume:
		return s.Store.Update(ctx, target, apply)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *CalibrationAdapter) PauseUpdates(corpus *calibration.Corpus, ready chan<- chan struct{}) error {
	coordinator, err := calibration.NewCoordinator(calibration.StandaloneBackground, pausedCalibrationStore{a, ready}, a, corpus)
	if err != nil {
		return err
	}
	a.coordinator = coordinator
	return nil
}

func (a *CalibrationAdapter) SavedSampleRev(g policy.Grant, space [32]byte) (uint64, error) {
	v, err := a.runtime.Pin(context.Background(), g)
	if err != nil {
		return 0, err
	}
	defer v.Close()
	saved, _, err := v.CalibrationSnapshot(space)
	return saved.Target.SampleRev, err
}
