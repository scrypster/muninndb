package storage

import (
	"time"
)

// Lease is an advisory ownership lease attached to an engram, giving a fleet of
// agents that share a vault work-queue semantics over the memories they process.
// It is stored as a sidecar record (0x2A key prefix) next to the engram it
// guards — an attribute of the work-memory itself, not a free-standing lock.
// A zero Lease (empty Owner) means the engram is unleased.
//
// Staleness is a pure function of (Heartbeat, TTLSeconds, now) evaluated at read
// time: a lease is live only while now-heartbeat <= ttl, so a crashed owner's
// hold falls away automatically once the TTL elapses, with no background reaper
// and no action required from the dead owner.
type Lease struct {
	// Owner uniquely identifies the holder across hosts and sessions,
	// conventionally "{host}:{session}". Empty means no owner.
	Owner string `json:"owner"`
	// Heartbeat is the Unix-nanosecond server timestamp of the last claim/refresh.
	Heartbeat int64 `json:"heartbeat"`
	// TTLSeconds is the lease duration chosen by the acquirer. The lease is stale
	// once now-heartbeat exceeds it; it must be positive for a held lease.
	TTLSeconds int64 `json:"ttl"`
}

// IsZero reports whether no owner holds the lease.
func (l Lease) IsZero() bool { return l.Owner == "" }

// Expired reports whether the lease is stale at the given server time.
// An unowned lease, or one with a non-positive TTL, is always expired.
func (l Lease) Expired(now time.Time) bool {
	if l.Owner == "" || l.TTLSeconds <= 0 {
		return true
	}
	age := now.UnixNano() - l.Heartbeat
	return age > l.TTLSeconds*int64(time.Second)
}

// Live reports whether the lease is currently held (owned and not expired).
func (l Lease) Live(now time.Time) bool {
	return l.Owner != "" && !l.Expired(now)
}

// CASCondition expresses the expected current value that CompareAndSet guards
// against. A nil field is ignored; every non-nil field must match for the
// mutation to apply.
type CASCondition struct {
	// State, when non-nil, requires the engram's current lifecycle state to equal it.
	State *LifecycleState
	// Lease, when non-nil, requires the engram's current lease to equal it exactly
	// (owner, heartbeat and ttl). A pointer to the zero Lease requires "unleased".
	// Comparing the whole lease — not just the owner — makes a concurrent refresh,
	// which advances the heartbeat, invalidate a stale-reclaim attempt.
	Lease *Lease
}

// CASMutation expresses the new value CompareAndSet applies when the condition holds.
type CASMutation struct {
	// State, when non-nil, is the new lifecycle state.
	State *LifecycleState
	// Lease, when non-nil, replaces the lease sidecar. A non-empty Owner writes the
	// lease; the zero Lease (empty Owner) removes it, making the engram immediately
	// visible to recall again.
	Lease *Lease
}

// CASOutcome reports the result of a CompareAndSet. On conflict (Applied=false),
// State and Lease carry the current observed values so the caller can retry or
// report the live owner without a second read.
type CASOutcome struct {
	Applied bool
	State   LifecycleState
	Lease   Lease
}
