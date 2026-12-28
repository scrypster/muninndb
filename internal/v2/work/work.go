package work

import (
	"context"
	"errors"
	"sort"
	"sync"
)

type Ticket uint64

type DeferReason string

const (
	DeferFutureTimer    DeferReason = "future_timer"
	DeferPausedProvider DeferReason = "paused_operator_action"
)

var (
	ErrUnknownTicket   = errors.New("work: unknown ticket")
	ErrParentNotActive = errors.New("work: parent ticket is not active")
	ErrTicketNotActive = errors.New("work: ticket is not active")
	ErrInvalidReason   = errors.New("work: empty defer reason")
)

type DeferredItem struct {
	Ticket     Ticket
	RootTicket Ticket
	Reason     DeferReason
	Detail     string
}

type DrainReport struct {
	TargetTicket     Ticket
	CompletedTickets uint64
	Deferred         []DeferredItem
}

type entryState uint8

const (
	stateActive   entryState = 1
	stateDeferred entryState = 2
)

type ticketEntry struct {
	id     Ticket
	root   Ticket
	parent Ticket
	state  entryState
	reason DeferReason
	detail string
}

type Tracker struct {
	mu         sync.Mutex
	nextID     uint64
	completed  uint64
	entries    map[Ticket]*ticketEntry
	rootActive map[Ticket]int
	deferred   map[Ticket]DeferredItem
	notifyCh   chan struct{}
}

func NewTracker() *Tracker {
	return &Tracker{
		entries:    make(map[Ticket]*ticketEntry),
		rootActive: make(map[Ticket]int),
		deferred:   make(map[Ticket]DeferredItem),
		notifyCh:   make(chan struct{}),
	}
}

func (t *Tracker) Admit() Ticket {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextID++
	id := Ticket(t.nextID)
	t.entries[id] = &ticketEntry{
		id:    id,
		root:  id,
		state: stateActive,
	}
	t.rootActive[id] = 1
	return id
}

func (t *Tracker) SpawnChild(parentTicket Ticket) (Ticket, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	parent, ok := t.entries[parentTicket]
	if !ok {
		return 0, ErrParentNotActive
	}
	if parent.state != stateActive {
		return 0, ErrParentNotActive
	}
	t.nextID++
	id := Ticket(t.nextID)
	t.entries[id] = &ticketEntry{
		id:     id,
		root:   parent.root,
		parent: parentTicket,
		state:  stateActive,
	}
	t.rootActive[parent.root]++
	return id, nil
}

func (t *Tracker) Complete(ticket Ticket) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[ticket]
	if !ok {
		return ErrUnknownTicket
	}
	delete(t.entries, ticket)
	t.completed++
	switch e.state {
	case stateActive:
		t.decrementRootLocked(e.root)
	case stateDeferred:
		delete(t.deferred, ticket)
		t.broadcastLocked()
	}
	return nil
}

func (t *Tracker) Defer(ticket Ticket, reason DeferReason) error {
	return t.DeferWithDetail(ticket, reason, "")
}

func (t *Tracker) DeferWithDetail(ticket Ticket, reason DeferReason, detail string) error {
	if reason == "" {
		return ErrInvalidReason
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[ticket]
	if !ok {
		return ErrUnknownTicket
	}
	if e.state != stateActive {
		return ErrTicketNotActive
	}
	e.state = stateDeferred
	e.reason = reason
	e.detail = detail
	t.deferred[ticket] = DeferredItem{
		Ticket:     ticket,
		RootTicket: e.root,
		Reason:     reason,
		Detail:     detail,
	}
	t.decrementRootLocked(e.root)
	return nil
}

func (t *Tracker) Resume(ticket Ticket) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[ticket]
	if !ok {
		return ErrUnknownTicket
	}
	if e.state != stateDeferred {
		return nil
	}
	e.state = stateActive
	e.reason = ""
	e.detail = ""
	delete(t.deferred, ticket)
	t.rootActive[e.root]++
	return nil
}

func (t *Tracker) LatestTicket() Ticket {
	t.mu.Lock()
	defer t.mu.Unlock()
	return Ticket(t.nextID)
}

func (t *Tracker) WaitIdle(ctx context.Context, upTo Ticket) (DrainReport, error) {
	for {
		t.mu.Lock()
		if !t.hasRunnableThroughLocked(upTo) {
			report := t.buildReportLocked(upTo)
			t.mu.Unlock()
			return report, nil
		}
		ch := t.notifyCh
		t.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return DrainReport{TargetTicket: upTo}, ctx.Err()
		}
	}
}

func (t *Tracker) decrementRootLocked(root Ticket) {
	rem := t.rootActive[root] - 1
	if rem <= 0 {
		delete(t.rootActive, root)
		t.broadcastLocked()
		return
	}
	t.rootActive[root] = rem
}

func (t *Tracker) broadcastLocked() {
	close(t.notifyCh)
	t.notifyCh = make(chan struct{})
}

func (t *Tracker) hasRunnableThroughLocked(upTo Ticket) bool {
	if upTo == 0 {
		return false
	}
	for root, count := range t.rootActive {
		if root <= upTo && count > 0 {
			return true
		}
	}
	return false
}

func (t *Tracker) buildReportLocked(upTo Ticket) DrainReport {
	var deferred []DeferredItem
	for _, item := range t.deferred {
		if item.RootTicket <= upTo {
			deferred = append(deferred, item)
		}
	}
	sort.Slice(deferred, func(i, j int) bool {
		return deferred[i].Ticket < deferred[j].Ticket
	})
	return DrainReport{
		TargetTicket:     upTo,
		CompletedTickets: t.completed,
		Deferred:         deferred,
	}
}
