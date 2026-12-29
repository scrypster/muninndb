package policy

import (
	"errors"
	"strings"
	"sync"
	"time"
)

type OpClass uint8

const (
	OpNone    OpClass = 0
	OpControl OpClass = 1
	OpRead    OpClass = 2
	OpAppend  OpClass = 3
	OpMutate  OpClass = 4
	OpAdmin   OpClass = 5
)

type Mode uint8

const (
	ModeInvalid Mode = 0
	ModeObserve Mode = 1
	ModeWrite   Mode = 2
	ModeAppend  Mode = 3
	ModeFull    Mode = 4
	ModeAdmin   Mode = 5
)

var (
	ErrInvalidGrant         = errors.New("policy: invalid grant")
	ErrPermissionDenied     = errors.New("policy: permission denied")
	ErrGrantExpired         = errors.New("policy: grant expired")
	ErrInvalidPeerGrant     = errors.New("policy: invalid peer grant")
	ErrInvalidRecoveryGrant = errors.New("policy: invalid recovery grant")
)

type Grant struct {
	valid       bool
	principal   string
	mode        Mode
	datasetID   [16]byte
	vaultID     [16]byte
	incarnation [16]byte
	opClass     OpClass
	readOnly    bool
	issuedRev   uint64
	hasExpiry   bool
	expiresAtNs int64
	credHash    [32]byte
}

type GrantSpec struct {
	Principal   string
	Mode        Mode
	DatasetID   [16]byte
	VaultID     [16]byte
	Incarnation [16]byte
	OpClass     OpClass
	ReadOnly    bool
	IssuedRev   uint64
	HasExpiry   bool
	ExpiresAtNs int64
	CredHash    [32]byte
}

func IssueGrant(spec GrantSpec) (Grant, error) {
	var zeroID [16]byte
	if spec.DatasetID == zeroID || spec.OpClass == OpNone || spec.Mode == ModeInvalid {
		return Grant{}, ErrInvalidGrant
	}
	if spec.OpClass != OpAdmin && spec.VaultID == zeroID {
		return Grant{}, ErrInvalidGrant
	}
	if spec.VaultID != zeroID && spec.Incarnation == zeroID {
		return Grant{}, ErrInvalidGrant
	}
	if !modePermitsOp(spec.Mode, spec.OpClass) {
		return Grant{}, ErrPermissionDenied
	}
	readOnly := spec.ReadOnly || spec.Mode == ModeObserve
	if readOnly && (spec.OpClass == OpAppend || spec.OpClass == OpMutate || spec.OpClass == OpAdmin) {
		return Grant{}, ErrPermissionDenied
	}
	return Grant{
		valid:       true,
		principal:   strings.Clone(spec.Principal),
		mode:        spec.Mode,
		datasetID:   spec.DatasetID,
		vaultID:     spec.VaultID,
		incarnation: spec.Incarnation,
		opClass:     spec.OpClass,
		readOnly:    readOnly,
		issuedRev:   spec.IssuedRev,
		hasExpiry:   spec.HasExpiry,
		expiresAtNs: spec.ExpiresAtNs,
		credHash:    spec.CredHash,
	}, nil
}

func modePermitsOp(m Mode, op OpClass) bool {
	switch m {
	case ModeObserve:
		return op == OpControl || op == OpRead
	case ModeWrite:
		return op == OpControl || op == OpAppend || op == OpMutate
	case ModeAppend:
		return op == OpControl || op == OpRead || op == OpAppend
	case ModeFull:
		return op == OpControl || op == OpRead || op == OpAppend || op == OpMutate
	case ModeAdmin:
		return op >= OpControl && op <= OpAdmin
	default:
		return false
	}
}

func (g Grant) Valid() bool {
	return g.valid
}

func (g Grant) ValidAt(nowNs int64) error {
	if !g.valid {
		return ErrInvalidGrant
	}
	if g.hasExpiry && nowNs >= g.expiresAtNs {
		return ErrGrantExpired
	}
	return nil
}

func (g Grant) Allows(op OpClass, nowNs int64) error {
	if err := g.ValidAt(nowNs); err != nil {
		return err
	}
	if !modePermitsOp(g.mode, op) {
		return ErrPermissionDenied
	}
	if g.readOnly && (op == OpAppend || op == OpMutate || op == OpAdmin) {
		return ErrPermissionDenied
	}
	if op > g.opClass {
		return ErrPermissionDenied
	}
	return nil
}

func (g Grant) Principal() string        { return g.principal }
func (g Grant) Mode() Mode               { return g.mode }
func (g Grant) DatasetID() [16]byte      { return g.datasetID }
func (g Grant) VaultID() [16]byte        { return g.vaultID }
func (g Grant) Incarnation() [16]byte    { return g.incarnation }
func (g Grant) OpClass() OpClass         { return g.opClass }
func (g Grant) ReadOnly() bool           { return g.readOnly }
func (g Grant) IssuedRev() uint64        { return g.issuedRev }
func (g Grant) CredHash() [32]byte       { return g.credHash }
func (g Grant) ExpiresAt() (int64, bool) { return g.expiresAtNs, g.hasExpiry }

type PeerGrant struct {
	valid            bool
	peerID           string
	term             uint64
	historyID        [16]byte
	validUntilMonoNs int64
	liveCheck        func(nowMonoNs int64) bool
}

func IssuePeerGrant(peerID string, term uint64, historyID [16]byte, validUntilMonoNs int64) (PeerGrant, error) {
	return IssuePeerGrantWithAuthority(peerID, term, historyID, validUntilMonoNs, nil)
}

func IssuePeerGrantWithAuthority(peerID string, term uint64, historyID [16]byte, validUntilMonoNs int64, liveCheck func(nowMonoNs int64) bool) (PeerGrant, error) {
	var zero [16]byte
	if peerID == "" || term == 0 || historyID == zero || validUntilMonoNs <= 0 {
		return PeerGrant{}, ErrInvalidPeerGrant
	}
	return PeerGrant{
		valid:            true,
		peerID:           strings.Clone(peerID),
		term:             term,
		historyID:        historyID,
		validUntilMonoNs: validUntilMonoNs,
		liveCheck:        liveCheck,
	}, nil
}

func (p PeerGrant) Valid() bool         { return p.valid }
func (p PeerGrant) PeerID() string      { return p.peerID }
func (p PeerGrant) Term() uint64        { return p.term }
func (p PeerGrant) HistoryID() [16]byte { return p.historyID }
func (p PeerGrant) ValidUntilMonoNs() int64 {
	return p.validUntilMonoNs
}
func (p PeerGrant) LiveAt(nowMonoNs int64) bool {
	if !p.valid || p.validUntilMonoNs <= 0 || nowMonoNs >= p.validUntilMonoNs {
		return false
	}
	if p.liveCheck != nil && !p.liveCheck(nowMonoNs) {
		return false
	}
	return true
}

type RecoveryGrantSpec struct {
	Operator         string
	HistoryID        [16]byte
	TargetDatasetID  [16]byte
	TargetSeq        uint64
	TargetDigest     [32]byte
	ContentDigest    [32]byte
	ProofsDigest     [32]byte
	ManifestDigest   [32]byte
	ClearHalt        bool
	AllowRollback    bool
	ValidUntilMonoNs int64
	LiveCheck        func(nowMonoNs int64) bool
}

type RecoveryGrant struct {
	valid            bool
	operator         string
	historyID        [16]byte
	targetDatasetID  [16]byte
	targetSeq        uint64
	targetDigest     [32]byte
	contentDigest    [32]byte
	proofsDigest     [32]byte
	manifestDigest   [32]byte
	clearHalt        bool
	allowRollback    bool
	validUntilMonoNs int64
	liveCheck        func(nowMonoNs int64) bool
}

func IssueRecoveryGrant(spec RecoveryGrantSpec) (RecoveryGrant, error) {
	var zero16 [16]byte
	var zero32 [32]byte
	if spec.Operator == "" || spec.HistoryID == zero16 || spec.TargetDatasetID == zero16 ||
		spec.ContentDigest == zero32 || spec.ProofsDigest == zero32 || spec.ManifestDigest == zero32 ||
		spec.ValidUntilMonoNs <= 0 {
		return RecoveryGrant{}, ErrInvalidRecoveryGrant
	}
	if spec.TargetSeq > 0 && spec.TargetDigest == zero32 {
		return RecoveryGrant{}, ErrInvalidRecoveryGrant
	}
	return RecoveryGrant{
		valid:            true,
		operator:         strings.Clone(spec.Operator),
		historyID:        spec.HistoryID,
		targetDatasetID:  spec.TargetDatasetID,
		targetSeq:        spec.TargetSeq,
		targetDigest:     spec.TargetDigest,
		contentDigest:    spec.ContentDigest,
		proofsDigest:     spec.ProofsDigest,
		manifestDigest:   spec.ManifestDigest,
		clearHalt:        spec.ClearHalt,
		allowRollback:    spec.AllowRollback,
		validUntilMonoNs: spec.ValidUntilMonoNs,
		liveCheck:        spec.LiveCheck,
	}, nil
}

func (r RecoveryGrant) Valid() bool               { return r.valid }
func (r RecoveryGrant) Operator() string          { return r.operator }
func (r RecoveryGrant) HistoryID() [16]byte       { return r.historyID }
func (r RecoveryGrant) TargetDatasetID() [16]byte { return r.targetDatasetID }
func (r RecoveryGrant) TargetSeq() uint64         { return r.targetSeq }
func (r RecoveryGrant) TargetDigest() [32]byte    { return r.targetDigest }
func (r RecoveryGrant) ContentDigest() [32]byte   { return r.contentDigest }
func (r RecoveryGrant) ProofsDigest() [32]byte    { return r.proofsDigest }
func (r RecoveryGrant) ManifestDigest() [32]byte  { return r.manifestDigest }
func (r RecoveryGrant) ClearHalt() bool           { return r.clearHalt }
func (r RecoveryGrant) AllowRollback() bool       { return r.allowRollback }
func (r RecoveryGrant) LiveAt(nowMonoNs int64) bool {
	if !r.valid || r.validUntilMonoNs <= 0 || nowMonoNs >= r.validUntilMonoNs {
		return false
	}
	if r.liveCheck != nil && !r.liveCheck(nowMonoNs) {
		return false
	}
	return true
}

type Resolved struct {
	Principal string
	Mode      Mode
	ReadOnly  bool
	IssuedRev uint64
}

func (g Grant) Resolved() Resolved {
	return Resolved{
		Principal: g.principal,
		Mode:      g.mode,
		ReadOnly:  g.readOnly,
		IssuedRev: g.issuedRev,
	}
}

type Clock interface {
	NowUnixNano() int64
	MonotonicNano() int64
}

type SystemClock struct {
	start time.Time
}

func NewSystemClock() *SystemClock {
	return &SystemClock{start: time.Now()}
}

func (c *SystemClock) NowUnixNano() int64 {
	return time.Now().UTC().UnixNano()
}

func (c *SystemClock) MonotonicNano() int64 {
	return time.Since(c.start).Nanoseconds()
}

type ManualClock struct {
	mu     sync.Mutex
	wallNs int64
	monoNs int64
}

func NewManualClock(startWallNs int64) *ManualClock {
	return &ManualClock{wallNs: startWallNs, monoNs: 1}
}

func (c *ManualClock) NowUnixNano() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wallNs
}

func (c *ManualClock) MonotonicNano() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.monoNs
}

func (c *ManualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ns := d.Nanoseconds()
	c.wallNs += ns
	c.monoNs += ns
}

func (c *ManualClock) SetWall(ns int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wallNs = ns
}
