package provider

import (
	"sync"
	"time"
)

type AccountKey struct {
	Endpoint      string
	CredentialRef string
}

func (k AccountKey) Valid() bool {
	return k.Endpoint != "" && k.CredentialRef != ""
}

type accountState struct {
	epoch          uint64
	pauseEpoch     uint64
	retryNotBefore time.Time
	paused         bool
	pausedStatus   int
	pausedReason   string
}

type AccountEventKind uint8

const (
	AccountEventUpdated AccountEventKind = iota
	AccountEventPauseCleared
)

type AccountEvent struct {
	Kind            AccountEventKind
	AccountKey      AccountKey
	Epoch           uint64
	ClearedEpoch    uint64
	ClearedThrottle bool
}

type accountSubscriber struct {
	id uint64
	fn func(AccountEvent)
}

type AccountCoordinator struct {
	mu        sync.RWMutex
	accounts  map[AccountKey]*accountState
	subs      map[AccountKey][]accountSubscriber
	nextSub   uint64
	nextEpoch uint64
}

func NewAccountCoordinator() *AccountCoordinator {
	return &AccountCoordinator{
		accounts: make(map[AccountKey]*accountState),
		subs:     make(map[AccountKey][]accountSubscriber),
	}
}

func (a *AccountCoordinator) Register(key AccountKey, onChange func()) func() {
	if onChange == nil {
		return func() {}
	}
	return a.registerEvents(key, func(AccountEvent) { onChange() })
}

func (a *AccountCoordinator) registerEvents(key AccountKey, onChange func(AccountEvent)) func() {
	if a == nil || !key.Valid() || onChange == nil {
		return func() {}
	}
	a.mu.Lock()
	a.nextSub++
	id := a.nextSub
	a.subs[key] = append(a.subs[key], accountSubscriber{id: id, fn: onChange})
	a.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			list := a.subs[key]
			for i := range list {
				if list[i].id == id {
					list = append(list[:i], list[i+1:]...)
					break
				}
			}
			if len(list) == 0 {
				delete(a.subs, key)
			} else {
				a.subs[key] = list
			}
			a.mu.Unlock()
		})
	}
}

func (a *AccountCoordinator) Epoch(key AccountKey) uint64 {
	if a == nil || !key.Valid() {
		return 0
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if st, ok := a.accounts[key]; ok {
		return st.epoch
	}
	return 0
}

func (a *AccountCoordinator) PauseEpoch(key AccountKey) (bool, uint64) {
	if a == nil || !key.Valid() {
		return false, 0
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	st, ok := a.accounts[key]
	if !ok || !st.paused {
		return false, 0
	}
	return true, st.pauseEpoch
}

func (a *AccountCoordinator) RecordThrottle(key AccountKey, until time.Time) {
	_, notify := a.recordThrottle(key, until)
	if notify != nil {
		notify()
	}
}

func (a *AccountCoordinator) recordThrottle(key AccountKey, until time.Time) (uint64, func()) {
	if a == nil || !key.Valid() {
		return 0, nil
	}
	a.mu.Lock()
	st := a.getOrCreateLocked(key)
	changed := false
	if until.After(st.retryNotBefore) {
		st.retryNotBefore = until
		a.nextEpoch++
		st.epoch = a.nextEpoch
		changed = true
	}
	epoch := st.epoch
	var callbacks []func(AccountEvent)
	if changed {
		callbacks = a.copyCallbacksLocked(key)
	}
	a.mu.Unlock()
	if !changed || len(callbacks) == 0 {
		return epoch, nil
	}
	ev := AccountEvent{
		Kind:       AccountEventUpdated,
		AccountKey: key,
		Epoch:      epoch,
	}
	return epoch, func() { notifyAccountSubscribers(callbacks, ev) }
}

func (a *AccountCoordinator) RecordOperatorPause(key AccountKey, statusCode int, reason string) {
	_, notify := a.recordOperatorPause(key, statusCode, reason)
	if notify != nil {
		notify()
	}
}

func (a *AccountCoordinator) recordOperatorPause(key AccountKey, statusCode int, reason string) (uint64, func()) {
	if a == nil || !key.Valid() {
		return 0, nil
	}
	a.mu.Lock()
	st := a.getOrCreateLocked(key)
	st.paused = true
	st.pausedStatus = statusCode
	st.pausedReason = reason
	a.nextEpoch++
	st.epoch = a.nextEpoch
	st.pauseEpoch = st.epoch
	epoch := st.epoch
	callbacks := a.copyCallbacksLocked(key)
	a.mu.Unlock()
	if len(callbacks) == 0 {
		return epoch, nil
	}
	ev := AccountEvent{
		Kind:       AccountEventUpdated,
		AccountKey: key,
		Epoch:      epoch,
	}
	return epoch, func() { notifyAccountSubscribers(callbacks, ev) }
}

func (a *AccountCoordinator) Clear(key AccountKey) {
	if a == nil || !key.Valid() {
		return
	}
	a.mu.Lock()
	st, ok := a.accounts[key]
	if !ok {
		a.mu.Unlock()
		return
	}
	wasActive := st.paused || !st.retryNotBefore.IsZero()
	st.paused = false
	st.pausedStatus = 0
	st.pausedReason = ""
	st.pauseEpoch = 0
	st.retryNotBefore = time.Time{}
	var epoch uint64
	if wasActive {
		a.nextEpoch++
		st.epoch = a.nextEpoch
		epoch = st.epoch
	}
	callbacks := a.copyCallbacksLocked(key)
	a.mu.Unlock()
	if wasActive {
		notifyAccountSubscribers(callbacks, AccountEvent{
			Kind:       AccountEventUpdated,
			AccountKey: key,
			Epoch:      epoch,
		})
	}
}

func (a *AccountCoordinator) ClearIfEpoch(key AccountKey, expectedEpoch uint64) bool {
	ok, notify := a.clearIfEpochAt(key, expectedEpoch, time.Time{})
	if notify != nil {
		notify()
	}
	return ok
}

func (a *AccountCoordinator) ClearIfEpochAt(key AccountKey, expectedEpoch uint64, now time.Time) bool {
	ok, notify := a.clearIfEpochAt(key, expectedEpoch, now)
	if notify != nil {
		notify()
	}
	return ok
}

type accountRecoveryResult struct {
	clearedPause     bool
	pauseStillActive bool
	pauseStatus      int
	pauseReason      string
	pauseEpoch       uint64
	throttleUntil    time.Time
}

func (a *AccountCoordinator) clearPauseForProbeAt(key AccountKey, expectedPauseEpoch uint64, now time.Time) (accountRecoveryResult, func()) {
	return a.clearPauseAt(key, func(pauseEpoch uint64) bool {
		return expectedPauseEpoch > 0 && pauseEpoch == expectedPauseEpoch
	}, now)
}

func (a *AccountCoordinator) clearPauseUpToEpochAt(key AccountKey, maxEpoch uint64, now time.Time) (accountRecoveryResult, func()) {
	return a.clearPauseAt(key, func(pauseEpoch uint64) bool {
		return pauseEpoch <= maxEpoch
	}, now)
}

func (a *AccountCoordinator) clearPauseAt(key AccountKey, canClearPause func(pauseEpoch uint64) bool, now time.Time) (accountRecoveryResult, func()) {
	if a == nil || !key.Valid() {
		return accountRecoveryResult{}, nil
	}
	a.mu.Lock()
	st, ok := a.accounts[key]
	if !ok {
		a.mu.Unlock()
		return accountRecoveryResult{}, nil
	}
	var res accountRecoveryResult
	clearedPause := false
	if st.paused {
		if canClearPause(st.pauseEpoch) {
			st.paused = false
			st.pausedStatus = 0
			st.pausedReason = ""
			st.pauseEpoch = 0
			clearedPause = true
			res.clearedPause = true
		} else {
			res.pauseStillActive = true
			res.pauseStatus = st.pausedStatus
			res.pauseReason = st.pausedReason
			res.pauseEpoch = st.pauseEpoch
		}
	}
	clearedExpiredThrottle := false
	if !st.retryNotBefore.IsZero() {
		if !now.IsZero() && !st.retryNotBefore.After(now) {
			st.retryNotBefore = time.Time{}
			clearedExpiredThrottle = true
		} else {
			res.throttleUntil = st.retryNotBefore
		}
	}
	wasActive := clearedPause || clearedExpiredThrottle
	var epoch uint64
	var callbacks []func(AccountEvent)
	if wasActive {
		a.nextEpoch++
		st.epoch = a.nextEpoch
		epoch = st.epoch
		callbacks = a.copyCallbacksLocked(key)
	}
	a.mu.Unlock()
	if !wasActive || len(callbacks) == 0 {
		return res, nil
	}
	ev := AccountEvent{
		Kind:            AccountEventUpdated,
		AccountKey:      key,
		Epoch:           epoch,
		ClearedThrottle: clearedExpiredThrottle,
	}
	if clearedPause {
		ev.Kind = AccountEventPauseCleared
		ev.ClearedEpoch = epoch
	}
	return res, func() { notifyAccountSubscribers(callbacks, ev) }
}

func (a *AccountCoordinator) clearIfEpochAt(key AccountKey, expectedEpoch uint64, now time.Time) (bool, func()) {
	if a == nil || !key.Valid() {
		return true, nil
	}
	a.mu.Lock()
	st, ok := a.accounts[key]
	if !ok {
		a.mu.Unlock()
		return expectedEpoch == 0, nil
	}
	if st.epoch != expectedEpoch {
		a.mu.Unlock()
		return false, nil
	}
	wasPaused := st.paused
	clearExpiredThrottle := !st.retryNotBefore.IsZero() && !now.IsZero() && !st.retryNotBefore.After(now)
	wasActive := wasPaused || clearExpiredThrottle
	st.paused = false
	st.pausedStatus = 0
	st.pausedReason = ""
	st.pauseEpoch = 0
	if clearExpiredThrottle {
		st.retryNotBefore = time.Time{}
	}
	var epoch uint64
	if wasActive {
		a.nextEpoch++
		st.epoch = a.nextEpoch
		epoch = st.epoch
	}
	var callbacks []func(AccountEvent)
	if wasActive {
		callbacks = a.copyCallbacksLocked(key)
	}
	a.mu.Unlock()
	if !wasActive || len(callbacks) == 0 {
		return true, nil
	}
	ev := AccountEvent{
		Kind:            AccountEventUpdated,
		AccountKey:      key,
		Epoch:           epoch,
		ClearedThrottle: clearExpiredThrottle,
	}
	if wasPaused {
		ev.Kind = AccountEventPauseCleared
		ev.ClearedEpoch = epoch
	}
	return true, func() { notifyAccountSubscribers(callbacks, ev) }
}

func (a *AccountCoordinator) ThrottleRemaining(key AccountKey, now time.Time) time.Duration {
	if a == nil || !key.Valid() {
		return 0
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	st, ok := a.accounts[key]
	if !ok || !st.retryNotBefore.After(now) {
		return 0
	}
	return st.retryNotBefore.Sub(now)
}

func (a *AccountCoordinator) Check(key AccountKey, now time.Time) (paused bool, status int, reason string, retryAfter time.Duration) {
	if a == nil || !key.Valid() {
		return false, 0, "", 0
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	st, ok := a.accounts[key]
	if !ok {
		return false, 0, "", 0
	}
	if st.retryNotBefore.After(now) {
		retryAfter = st.retryNotBefore.Sub(now)
	}
	if st.paused {
		return true, st.pausedStatus, st.pausedReason, retryAfter
	}
	if retryAfter > 0 {
		return false, 429, "account rate limited", retryAfter
	}
	return false, 0, "", 0
}

func (a *AccountCoordinator) getOrCreateLocked(key AccountKey) *accountState {
	st, ok := a.accounts[key]
	if !ok {
		st = &accountState{}
		a.accounts[key] = st
	}
	return st
}

func (a *AccountCoordinator) copyCallbacksLocked(key AccountKey) []func(AccountEvent) {
	list := a.subs[key]
	if len(list) == 0 {
		return nil
	}
	out := make([]func(AccountEvent), len(list))
	for i := range list {
		out[i] = list[i].fn
	}
	return out
}

func notifyAccountSubscribers(callbacks []func(AccountEvent), ev AccountEvent) {
	for _, fn := range callbacks {
		fn(ev)
	}
}
