package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/scrypster/muninndb/internal/stream"
	"golang.org/x/sync/errgroup"
)

const (
	defaultShutdownPhase1Graceful = 4500 * time.Millisecond
	defaultShutdownPhase1Total    = 5 * time.Second
	defaultShutdownPhase2Timeout  = 5 * time.Second
	defaultShutdownPhase3Timeout  = 5 * time.Second
	defaultShutdownPhase4Timeout  = 10 * time.Second
)

var (
	errShutdownPhase4Timeout = errors.New("shutdown phase 4 exceeded reserved storage close budget")
	errShutdownIncomplete    = errors.New("shutdown incomplete: active handlers or workers did not stop within budget")
)

type transportShutdown struct {
	name       string
	shutdown   func(context.Context) error
	forceClose func() error
}

type namedStop struct {
	name string
	stop func() error
}

type shutdownPlan struct {
	markNotReady      func()
	streamRegistry    *stream.Registry
	cancelServer      func()
	transports        []transportShutdown
	backgroundWorkers []namedStop
	stopEngine        func()
	cognitiveWorkers  []namedStop
	closeStore        func() error
	stopGroupCommit   func()
	closeAudit        func() error

	phase1Graceful time.Duration
	phase1Total    time.Duration
	phase2Timeout  time.Duration
	phase3Timeout  time.Duration
	phase4Timeout  time.Duration
}

func (p *shutdownPlan) withDefaults() shutdownPlan {
	out := *p
	if out.phase1Graceful <= 0 {
		out.phase1Graceful = defaultShutdownPhase1Graceful
	}
	if out.phase1Total <= 0 {
		out.phase1Total = defaultShutdownPhase1Total
	}
	if out.phase1Graceful > out.phase1Total {
		out.phase1Graceful = out.phase1Total
	}
	if out.phase2Timeout <= 0 {
		out.phase2Timeout = defaultShutdownPhase2Timeout
	}
	if out.phase3Timeout <= 0 {
		out.phase3Timeout = defaultShutdownPhase3Timeout
	}
	if out.phase4Timeout <= 0 {
		out.phase4Timeout = defaultShutdownPhase4Timeout
	}
	return out
}

func runGracefulShutdown(plan shutdownPlan) error {
	p := plan.withDefaults()
	p1Clean := runShutdownPhase1(p)
	p2Clean := runShutdownPhase2(p)
	p3Clean := runShutdownPhase3(p)
	if !p1Clean || !p2Clean || !p3Clean {
		slog.Error("shutdown incomplete: skipping Pebble close to avoid closing DB under live writers",
			"phase1_clean", p1Clean, "phase2_clean", p2Clean, "phase3_clean", p3Clean)
		var errs []error
		errs = append(errs, fmt.Errorf("%w (phase1=%v phase2=%v phase3=%v)", errShutdownIncomplete, p1Clean, p2Clean, p3Clean))
		if p.closeAudit != nil {
			if err := p.closeAudit(); err != nil {
				slog.Error("audit logger close error", "err", err)
				errs = append(errs, fmt.Errorf("audit close: %w", err))
			}
		}
		return errors.Join(errs...)
	}
	return runShutdownPhase4(p)
}

func runShutdownPhase1(p shutdownPlan) bool {
	if p.markNotReady != nil {
		p.markNotReady()
	}
	if p.streamRegistry != nil {
		p.streamRegistry.SealAndCancel("shutdown")
	}
	if len(p.transports) == 0 {
		return true
	}

	gracefulCtx, gracefulCancel := context.WithTimeout(context.Background(), p.phase1Graceful)
	defer gracefulCancel()

	finished := make([]atomic.Bool, len(p.transports))
	var hadErr atomic.Bool
	var g errgroup.Group
	for i, tr := range p.transports {
		i, tr := i, tr
		g.Go(func() error {
			defer finished[i].Store(true)
			if tr.shutdown == nil {
				return nil
			}
			if err := tr.shutdown(gracefulCtx); err != nil {
				hadErr.Store(true)
				if tr.forceClose != nil {
					slog.Error("shutdown phase 1: transport drain failed; force-closing straggler transport", "transport", tr.name, "err", err)
					_ = tr.forceClose()
				} else {
					slog.Error("shutdown phase 1: transport drain failed", "transport", tr.name, "err", err)
				}
			}
			return nil
		})
	}

	done := make(chan struct{})
	go func() {
		_ = g.Wait()
		close(done)
	}()

	graceTimer := time.NewTimer(p.phase1Graceful)
	defer graceTimer.Stop()
	hardTimer := time.NewTimer(p.phase1Total)
	defer hardTimer.Stop()

	for {
		select {
		case <-done:
			return !hadErr.Load()
		case <-graceTimer.C:
			for i, tr := range p.transports {
				if !finished[i].Load() && tr.forceClose != nil {
					slog.Warn("shutdown phase 1: grace deadline reached, force-closing transport", "transport", tr.name)
					_ = tr.forceClose()
				}
			}
		case <-hardTimer.C:
			slog.Error("shutdown phase 1 exceeded budget; straggler transports still running", "budget", p.phase1Total)
			return false
		}
	}
}

func runShutdownPhase2(p shutdownPlan) bool {
	if p.cancelServer != nil {
		p.cancelServer()
	}
	if len(p.backgroundWorkers) == 0 {
		return true
	}
	var g errgroup.Group
	for _, w := range p.backgroundWorkers {
		w := w
		if w.stop == nil {
			continue
		}
		g.Go(func() error {
			if err := w.stop(); err != nil {
				slog.Error("shutdown phase 2 worker stop error", "worker", w.name, "err", err)
			}
			return nil
		})
	}

	done := make(chan struct{})
	go func() {
		_ = g.Wait()
		close(done)
	}()

	timer := time.NewTimer(p.phase2Timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		slog.Error("shutdown phase 2 exceeded budget; background workers still running", "budget", p.phase2Timeout)
		return false
	}
}

func runShutdownPhase3(p shutdownPlan) bool {
	if p.stopEngine == nil && len(p.cognitiveWorkers) == 0 {
		return true
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if p.stopEngine != nil {
			p.stopEngine()
		}
		var g errgroup.Group
		for _, w := range p.cognitiveWorkers {
			w := w
			if w.stop == nil {
				continue
			}
			g.Go(func() error {
				if err := w.stop(); err != nil {
					slog.Error("shutdown phase 3 cognitive worker stop error", "worker", w.name, "err", err)
				}
				return nil
			})
		}
		_ = g.Wait()
	}()

	timer := time.NewTimer(p.phase3Timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		slog.Error("shutdown phase 3 exceeded budget; engine or cognitive workers still running", "budget", p.phase3Timeout)
		return false
	}
}

func runShutdownPhase4(p shutdownPlan) error {
	errCh := make(chan error, 1)
	go func() {
		var errs []error
		if p.closeStore != nil {
			if err := p.closeStore(); err != nil {
				slog.Error("store close error", "err", err)
				errs = append(errs, fmt.Errorf("store close: %w", err))
			}
		}
		if p.stopGroupCommit != nil {
			p.stopGroupCommit()
		}
		if p.closeAudit != nil {
			if err := p.closeAudit(); err != nil {
				slog.Error("audit logger close error", "err", err)
				errs = append(errs, fmt.Errorf("audit close: %w", err))
			}
		}
		errCh <- errors.Join(errs...)
	}()

	timer := time.NewTimer(p.phase4Timeout)
	defer timer.Stop()
	select {
	case err := <-errCh:
		return err
	case <-timer.C:
		slog.Error("shutdown phase 4 timed out", "budget", p.phase4Timeout)
		return errShutdownPhase4Timeout
	}
}
