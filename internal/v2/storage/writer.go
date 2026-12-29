package storage

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/replication"
	"github.com/scrypster/muninndb/internal/v2/work"
)

type snapshotRoot struct {
	snap              *pebble.Snapshot
	cacheGen          uint64
	datasetID         [16]byte
	physicalDataset   [16]byte
	seq               uint64
	policyRev         uint64
	spaceRev          uint64
	contradictsRev    contradictionRevisions
	role              RoleKind
	term              uint64
	leaderID          string
	vaultIncarnations map[[16]byte][16]byte
	vaultNames        map[string][16]byte
	retiredPages      map[retiredPageKey]codec.RetiredBitmapPage
	refs              int64
}

func rootAuthorityFromFence(fence RoleFence) (RoleKind, uint64, string) {
	switch fence.Role {
	case RoleLeader, RoleFollower:
		return fence.Role, fence.Term, strings.Clone(fence.LeaderID)
	default:
		return fence.Role, 0, ""
	}
}

type Store struct {
	db              *pebble.DB
	memStagingFS    bool
	clock           policy.Clock
	tracker         *work.Tracker
	datasetID       [16]byte
	physicalDataset [16]byte
	historyID       [16]byte
	grantVerifier   GrantVerifier
	snapshotAuth    SnapshotAuthenticator
	bodyCache       *bodyCache
	queue           *admissionQueue

	pubMu            sync.Mutex
	currentRoot      *snapshotRoot
	activeRoots      int64
	dbCloseRequested bool
	dbClosing        bool
	dbClosedCh       chan struct{}
	dbCloseErr       error

	snapInstallMu sync.Mutex

	fenced   atomic.Bool
	fatalErr atomic.Pointer[error]
	closed   atomic.Bool

	roleFence          RoleFence
	replMeta           codec.ReplicationMeta
	installingSnapshot bool
	activeInstallToken uint64
	nextInstallToken   atomic.Uint64
	cacheGen           uint64
	vecSeqCounter      atomic.Uint64
	nextProofGen       atomic.Uint64
	snapChunksWritten  atomic.Uint64

	onStageChunk           func(chunk uint64)
	onStageAfterProofs     func()
	onAfterRoleRootPublish func()
	onVerifyProofStep      func(step uint64)
	onAnchorScanStep       func(step uint64)

	writerCancel context.CancelFunc
	writerDone   chan struct{}
}

func Open(opts Options) (*Store, error) {
	if opts.Clock == nil {
		return nil, ErrInvalidRequest
	}
	var zeroID [16]byte
	datasetID := opts.DatasetID
	if datasetID == zeroID {
		datasetID = NewULIDAt(opts.Clock.NowUnixNano())
	}
	historyID := opts.HistoryID
	if historyID == zeroID {
		historyID = NewULIDAt(opts.Clock.NowUnixNano())
	}

	fenceState := &storeFenceSink{}
	pebbleOpts := &pebble.Options{
		ReadOnly:         opts.ReadOnly,
		ErrorIfNotExists: opts.ReadOnly || opts.MustExist,
		Lock:             opts.Lock,
		Logger:           fenceState,
		EventListener: &pebble.EventListener{
			BackgroundError: func(err error) {
				fenceState.record(err)
			},
		},
	}
	if opts.FS != nil {
		pebbleOpts.FS = opts.FS
	}
	path := opts.Path
	if path == "" {
		path = "pebble-v2"
	}
	db, err := pebble.Open(path, pebbleOpts)
	if err != nil {
		return nil, err
	}

	rootRec, err := loadOrInitNodeRoot(db, datasetID, historyID, opts.ReadOnly || opts.MustExist)
	if err != nil {
		_ = db.Close()
		if fErr := fenceState.err(); fErr != nil {
			return nil, joinFenceErr(err, fErr)
		}
		return nil, err
	}
	if fErr := fenceState.err(); fErr != nil {
		_ = db.Close()
		return nil, errors.Join(ErrStoreFenced, fErr)
	}
	physDataset := rootRec.PhysicalDataset
	if physDataset == zeroID {
		physDataset = rootRec.ActiveDataset
	}

	replMeta, err := loadReplicationMeta(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	role := opts.InitialRole
	if !opts.ReadOnly {
		durableHeadSeq, _ := durableHeadPosition(replMeta)
		if err := sweepOrphanDatasets(db, physDataset); err != nil || fenceState.err() != nil {
			_ = db.Close()
			return nil, joinFenceErr(err, fenceState.err())
		}
		if err := sweepOrphanProofGens(db, replMeta.ProofGen, durableHeadSeq); err != nil || fenceState.err() != nil {
			_ = db.Close()
			return nil, joinFenceErr(err, fenceState.err())
		}

		role, replMeta, _, err = applyRoleTransition(
			db,
			opts.Clock,
			rootRec.HistoryID,
			rootRec.ActiveSeq,
			RoleUnknown,
			replMeta,
			opts.InitialRole,
			true,
			fenceState.err,
		)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	snap := db.NewSnapshot()
	incarnations, names, err := scanVaultRegistrations(snap, physDataset)
	if err != nil {
		_ = snap.Close()
		_ = db.Close()
		return nil, err
	}
	retiredPages, err := scanRetiredBitmapPagesForVaults(snap, physDataset, incarnations)
	if err != nil {
		_ = snap.Close()
		_ = db.Close()
		return nil, err
	}
	maxVecSeq, err := scanMaxVectorSeqForVaults(snap, physDataset, incarnations)
	if err != nil {
		_ = snap.Close()
		_ = db.Close()
		return nil, err
	}

	tracker := opts.WorkTracker
	if tracker == nil {
		tracker = work.NewTracker()
	}

	rootRole, rootTerm, rootLeader := rootAuthorityFromFence(role)
	writerCtx, writerCancel := context.WithCancel(context.Background())
	s := &Store{
		db:              db,
		memStagingFS:    opts.InMemoryStaging || isExplicitMemFS(opts.FS),
		clock:           opts.Clock,
		tracker:         tracker,
		datasetID:       rootRec.ActiveDataset,
		physicalDataset: physDataset,
		historyID:       rootRec.HistoryID,
		grantVerifier:   opts.GrantVerifier,
		snapshotAuth:    opts.SnapshotAuth,
		bodyCache:       newBodyCache(opts.BodyCacheCapacity),
		queue:           newAdmissionQueue(opts),
		currentRoot: &snapshotRoot{
			snap:              snap,
			cacheGen:          1,
			datasetID:         rootRec.ActiveDataset,
			physicalDataset:   physDataset,
			seq:               rootRec.ActiveSeq,
			spaceRev:          rootRec.ActiveSeq,
			contradictsRev:    make(contradictionRevisions),
			role:              rootRole,
			term:              rootTerm,
			leaderID:          rootLeader,
			vaultIncarnations: incarnations,
			vaultNames:        names,
			retiredPages:      retiredPages,
			refs:              1,
		},
		activeRoots:  1,
		dbClosedCh:   make(chan struct{}),
		roleFence:    role,
		replMeta:     replMeta,
		cacheGen:     1,
		writerCancel: writerCancel,
		writerDone:   make(chan struct{}),
	}
	s.vecSeqCounter.Store(maxVecSeq)
	s.nextProofGen.Store(replMeta.ProofGen)
	fenceState.attach(s)
	if s.fenced.Load() {
		_ = snap.Close()
		_ = db.Close()
		return nil, s.fencedError()
	}

	if opts.ReadOnly {
		s.queue.Close()
		close(s.writerDone)
	} else {
		go s.writerLoop(writerCtx)
	}
	return s, nil
}

func (s *Store) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.queue.Close()
	<-s.writerDone
	s.writerCancel()

	var shouldCloseSnap *pebble.Snapshot
	var shouldCloseDB bool

	s.pubMu.Lock()
	root := s.currentRoot
	s.currentRoot = nil
	s.dbCloseRequested = true
	if root != nil {
		root.refs--
		if root.refs == 0 {
			shouldCloseSnap = root.snap
		}
	}
	if shouldCloseSnap == nil && s.activeRoots == 0 && !s.dbClosing {
		s.dbClosing = true
		shouldCloseDB = true
	}
	s.pubMu.Unlock()

	if shouldCloseSnap != nil {
		return s.closeSnapshotAndRelease(shouldCloseSnap)
	}
	if shouldCloseDB {
		err := s.db.Close()
		s.dbCloseErr = err
		close(s.dbClosedCh)
		return err
	}
	return nil
}

func (s *Store) WaitDBClosed(ctx context.Context) error {
	select {
	case <-s.dbClosedCh:
		return s.dbCloseErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Store) DatasetID() [16]byte {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	if s.currentRoot != nil {
		return s.currentRoot.datasetID
	}
	return s.datasetID
}

func (s *Store) PhysicalDatasetID() [16]byte {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	if s.currentRoot != nil {
		return s.currentRoot.physicalDataset
	}
	return s.physicalDataset
}

func (s *Store) HistoryID() [16]byte        { return s.historyID }
func (s *Store) WorkTracker() *work.Tracker { return s.tracker }
func (s *Store) Fenced() bool               { return s.fenced.Load() }

func (s *Store) allocateFreshPhysicalDataset() [16]byte {
	s.pubMu.Lock()
	curLogical := s.datasetID
	curPhysical := s.physicalDataset
	s.pubMu.Unlock()
	var zeroID [16]byte
	for {
		id := NewULIDAt(s.clock.NowUnixNano())
		if id != zeroID && id != curLogical && id != curPhysical {
			return id
		}
	}
}

func (s *Store) LookupVault(name string) (vaultID [16]byte, incarnationID [16]byte, found bool) {
	s.pubMu.Lock()
	root := s.currentRoot
	if root != nil {
		if vid, ok := root.vaultNames[name]; ok {
			vaultID = vid
			incarnationID = root.vaultIncarnations[vid]
			found = true
		}
	}
	s.pubMu.Unlock()
	return vaultID, incarnationID, found
}

func (s *Store) Pin(ctx context.Context, g policy.Grant) (View, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.closed.Load() {
		return nil, ErrStoreClosed
	}
	if s.fenced.Load() {
		return nil, ErrStoreFenced
	}
	nowNs := s.clock.NowUnixNano()
	if err := g.Allows(policy.OpRead, nowNs); err != nil {
		return nil, err
	}
	if s.grantVerifier != nil {
		if err := s.grantVerifier(g, nowNs); err != nil {
			return nil, err
		}
	}
	root := s.pinCurrentRoot()
	if root == nil {
		return nil, ErrStoreClosed
	}
	if g.DatasetID() != root.datasetID {
		_ = s.releaseRoot(root)
		return nil, policy.ErrPermissionDenied
	}
	if g.VaultID() == [16]byte{} && g.OpClass() == policy.OpAdmin {
		return &pinnedView{store: s, root: root, grant: g, scope: prefix.Scope{DatasetID: root.physicalDataset}}, nil
	}
	incID, ok := root.vaultIncarnations[g.VaultID()]
	if !ok {
		_ = s.releaseRoot(root)
		return nil, ErrVaultNotFound
	}
	var zeroID [16]byte
	if g.Incarnation() == zeroID || g.Incarnation() != incID {
		_ = s.releaseRoot(root)
		return nil, ErrIncarnationMismatch
	}
	return &pinnedView{
		store: s,
		root:  root,
		grant: g,
		scope: prefix.Scope{
			DatasetID:     root.physicalDataset,
			VaultID:       g.VaultID(),
			IncarnationID: incID,
		},
	}, nil
}

func (s *Store) Submit(ctx context.Context, g policy.Grant, req Prepared) (Commit, error) {
	return s.submit(ctx, g, req, nil)
}

func (s *Store) submit(ctx context.Context, g policy.Grant, req Prepared, cluster *clusterWrite) (Commit, error) {
	if req == nil || !req.isPrepared() {
		return Commit{}, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return Commit{}, err
	}
	if s.closed.Load() {
		return Commit{}, ErrStoreClosed
	}
	if s.fenced.Load() {
		return Commit{}, ErrStoreFenced
	}
	sessionBytes := addSaturatingBytes(int64(unsafe.Sizeof(writeEnvelope{})), int64(len(g.Principal())))
	if req.estimatedBytes() > s.queue.maxSingleBytes || sessionBytes > s.queue.maxSingleBytes {
		return Commit{}, ErrTooLarge
	}
	owned := req.cloneOwned()
	if owned == nil || !owned.isPrepared() {
		return Commit{}, ErrInvalidRequest
	}
	nowNs := s.clock.NowUnixNano()
	if err := checkCommandGrant(g, owned, nowNs); err != nil {
		return Commit{}, err
	}
	if g.DatasetID() != s.DatasetID() {
		return Commit{}, policy.ErrPermissionDenied
	}
	var zeroID [16]byte
	if !datasetCommand(owned.preparedKind()) && g.Incarnation() == zeroID {
		return Commit{}, ErrIncarnationMismatch
	}

	ticket := s.tracker.Admit()
	env := &writeEnvelope{
		kind:         envClientCommand,
		cluster:      cluster,
		vaultID:      g.VaultID(),
		priority:     owned.priority(),
		bytes:        owned.estimatedBytes(),
		sessionBytes: sessionBytes,
		grant:        g,
		prepared:     owned,
		ticket:       ticket,
		done:         make(chan envelopeResult, 1),
	}
	if err := s.queue.Enqueue(env); err != nil {
		_ = s.tracker.Complete(ticket)
		return Commit{}, err
	}

	select {
	case res := <-env.done:
		return res.commit, res.err
	case <-ctx.Done():
		return Commit{}, ctx.Err()
	}
}

func (s *Store) UpdateRole(ctx context.Context, fence RoleFence) error {
	if s.closed.Load() {
		return ErrStoreClosed
	}
	if s.fenced.Load() {
		return ErrStoreFenced
	}
	fence.LeaderID = strings.Clone(fence.LeaderID)
	sessionBytes := addSaturatingBytes(int64(unsafe.Sizeof(writeEnvelope{})), int64(len(fence.LeaderID)))
	env := &writeEnvelope{
		kind:         envUpdateRole,
		roleFence:    fence,
		sessionBytes: sessionBytes,
		done:         make(chan envelopeResult, 1),
	}
	if err := s.queue.Enqueue(env); err != nil {
		return err
	}
	select {
	case res := <-env.done:
		return res.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Store) AnchorStandaloneBaseline(ctx context.Context, fence RoleFence) (ReplicationPosition, error) {
	if err := ctx.Err(); err != nil {
		return ReplicationPosition{}, err
	}
	if s.closed.Load() {
		return ReplicationPosition{}, ErrStoreClosed
	}
	if s.fenced.Load() {
		return ReplicationPosition{}, ErrStoreFenced
	}
	if fence.Role != RoleLeader {
		return ReplicationPosition{}, ErrInvalidRequest
	}
	var zeroID [16]byte
	if fence.HistoryID == zeroID {
		fence.HistoryID = s.historyID
	} else if fence.HistoryID != s.historyID {
		return ReplicationPosition{}, ErrReplicationDigest
	}
	if !fence.LeaderActive(s.clock.MonotonicNano()) {
		return ReplicationPosition{}, ErrNotLeader
	}
	fence.LeaderID = strings.Clone(fence.LeaderID)

	return s.stageBaseline(ctx, fence)
}

func (s *Store) stageBaseline(ctx context.Context, fence RoleFence) (ReplicationPosition, error) {
	pinnedRoot := s.pinCurrentRoot()
	if pinnedRoot == nil {
		return ReplicationPosition{}, ErrStoreClosed
	}
	defer s.releaseRoot(pinnedRoot)

	if pinnedRoot.seq == 0 && fence.Role == RoleLeader {
		return ReplicationPosition{}, ErrInvalidRequest
	}
	if halted, err := dbHasReplicationHalt(pinnedRoot.snap); err != nil {
		return ReplicationPosition{}, err
	} else if halted {
		return ReplicationPosition{}, ErrReplicationHalted
	}
	meta, err := loadReplicationMetaReader(pinnedRoot.snap)
	if err != nil {
		return ReplicationPosition{}, err
	}
	localHeadSeq, _ := durableHeadPosition(meta)
	if localHeadSeq != 0 || meta.Term != 0 || meta.LeaderID != "" {
		return ReplicationPosition{}, ErrInvalidRequest
	}

	kvHasher := sha256.New()
	var entryCount uint64
	var totalBytes uint64
	needsRewrite := pinnedRoot.physicalDataset != pinnedRoot.datasetID
	for _, rng := range datasetReplicatedRanges(pinnedRoot.physicalDataset) {
		it, err := pinnedRoot.snap.NewIter(&pebble.IterOptions{
			LowerBound: rng.Lower,
			UpperBound: rng.Upper,
		})
		if err != nil {
			return ReplicationPosition{}, err
		}
		for it.First(); it.Valid(); it.Next() {
			if err := ctx.Err(); err != nil {
				_ = it.Close()
				return ReplicationPosition{}, err
			}
			k := it.Key()
			if !prefix.ReplicatedKey(k) {
				continue
			}
			outKey := k
			if needsRewrite {
				var ok bool
				outKey, ok = prefix.RewriteKeyDatasetID(k, pinnedRoot.datasetID)
				if !ok {
					_ = it.Close()
					return ReplicationPosition{}, ErrReplicationDigest
				}
			}
			val := it.Value()
			writeKVToHash(kvHasher, outKey, val)
			entryCount++
			totalBytes += uint64(len(outKey)) + uint64(len(val))
			if s.onAnchorScanStep != nil {
				s.onAnchorScanStep(entryCount)
			}
		}
		iterErr := it.Error()
		closeErr := it.Close()
		if iterErr != nil {
			return ReplicationPosition{}, iterErr
		}
		if closeErr != nil {
			return ReplicationPosition{}, closeErr
		}
	}
	if entryCount == 0 && fence.Role == RoleUnknown && pinnedRoot.seq == 0 {
		return ReplicationPosition{}, nil
	}
	if entryCount == 0 && fence.Role != RoleUnknown {
		return ReplicationPosition{}, ErrInvalidRequest
	}
	var kvSum [32]byte
	kvHasher.Sum(kvSum[:0])

	h := sha256.New()
	h.Write([]byte("muninn-v2-standalone-anchor-v1"))
	h.Write(pinnedRoot.datasetID[:])
	h.Write(s.historyID[:])
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], fence.Term)
	h.Write(buf[:])
	binary.BigEndian.PutUint64(buf[:], entryCount)
	h.Write(buf[:])
	binary.BigEndian.PutUint64(buf[:], totalBytes)
	h.Write(buf[:])
	h.Write(kvSum[:])
	var anchorDigest [32]byte
	h.Sum(anchorDigest[:0])

	sessionBytes := addSaturatingBytes(int64(unsafe.Sizeof(writeEnvelope{})), int64(len(fence.LeaderID)))
	env := &writeEnvelope{
		kind:         envAnchorStandalone,
		roleFence:    fence,
		sessionBytes: sessionBytes,
		stagedAnchor: &stagedAnchorCommit{
			pinnedActiveSeq:       pinnedRoot.seq,
			pinnedDatasetID:       pinnedRoot.datasetID,
			pinnedPhysicalDataset: pinnedRoot.physicalDataset,
			anchorDigest:          anchorDigest,
		},
		done: make(chan envelopeResult, 1),
	}
	if err := s.queue.Enqueue(env); err != nil {
		return ReplicationPosition{}, err
	}
	select {
	case res := <-env.done:
		return res.pos, res.err
	case <-ctx.Done():
		return ReplicationPosition{}, ctx.Err()
	}
}

func (s *Store) Apply(ctx context.Context, peer policy.PeerGrant, entry codec.ReplicationEntry) (ReplicationPosition, error) {
	return s.apply(ctx, peer, entry, nil)
}

func (s *Store) apply(ctx context.Context, peer policy.PeerGrant, entry codec.ReplicationEntry, cluster *clusterWrite) (ReplicationPosition, error) {
	if !peer.Valid() {
		return ReplicationPosition{}, policy.ErrInvalidPeerGrant
	}
	if s.closed.Load() {
		return ReplicationPosition{}, ErrStoreClosed
	}
	if s.fenced.Load() {
		return ReplicationPosition{}, ErrStoreFenced
	}
	rawFrameBytes := replicationEntryFrameBytes(entry)
	sessionBytes := addSaturatingBytes(int64(unsafe.Sizeof(writeEnvelope{})), int64(len(peer.PeerID())))
	if rawFrameBytes > s.queue.maxSingleBytes || sessionBytes > s.queue.maxSingleBytes {
		return ReplicationPosition{}, ErrTooLarge
	}
	ownedEntry := cloneReplicationEntry(entry)
	frameBytes := replicationEntryFrameBytes(ownedEntry)
	env := &writeEnvelope{
		kind:         envReplicaApply,
		cluster:      cluster,
		peerGrant:    peer,
		replEntry:    ownedEntry,
		bytes:        frameBytes,
		sessionBytes: sessionBytes,
		done:         make(chan envelopeResult, 1),
	}
	if err := s.queue.Enqueue(env); err != nil {
		return ReplicationPosition{}, err
	}
	select {
	case res := <-env.done:
		return res.pos, res.err
	case <-ctx.Done():
		return ReplicationPosition{}, ctx.Err()
	}
}

func (s *Store) InstallSnapshot(ctx context.Context, peer policy.PeerGrant, snap *VerifiedSnapshot) error {
	return s.installSnapshotCommon(ctx, peer, policy.RecoveryGrant{}, false, snap, nil)
}

func (s *Store) InstallRecoverySnapshot(ctx context.Context, peer policy.PeerGrant, recovery policy.RecoveryGrant, snap *VerifiedSnapshot) error {
	return s.installSnapshotCommon(ctx, peer, recovery, true, snap, nil)
}

func (s *Store) enqueueEndSnapshotInstall(token uint64) *writeEnvelope {
	endEnv := &writeEnvelope{
		kind:         envEndSnapshotInstall,
		installToken: token,
		sessionBytes: int64(unsafe.Sizeof(writeEnvelope{})),
		done:         make(chan envelopeResult, 1),
	}
	if err := s.queue.EnqueueControl(endEnv); err != nil {
		return nil
	}
	return endEnv
}

func (s *Store) clearSnapshotInstallSync(token uint64) {
	endEnv := s.enqueueEndSnapshotInstall(token)
	if endEnv != nil {
		<-endEnv.done
	}
}

func (s *Store) installSnapshotCommon(
	ctx context.Context,
	peer policy.PeerGrant,
	recovery policy.RecoveryGrant,
	hasRecovery bool,
	snap *VerifiedSnapshot,
	cluster *clusterWrite,
) error {
	if !peer.Valid() {
		return policy.ErrInvalidPeerGrant
	}
	if hasRecovery && !recovery.Valid() {
		return policy.ErrInvalidRecoveryGrant
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closed.Load() {
		return ErrStoreClosed
	}
	if s.fenced.Load() {
		return ErrStoreFenced
	}
	if snap == nil || !snap.verified {
		return ErrReplicationDigest
	}
	if s.snapshotAuth == nil {
		return ErrSnapshotUnauthenticated
	}

	manifest := cloneSnapshotManifest(snap.manifest)
	if err := validateSnapshotManifestHeader(manifest); err != nil {
		return err
	}
	if err := s.snapshotAuth.VerifyManifest(manifest); err != nil {
		return err
	}
	if !peer.LiveAt(s.clock.MonotonicNano()) {
		return errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
	}
	if peer.HistoryID() != s.historyID || manifest.HistoryID != s.historyID {
		return ErrReplicationDigest
	}
	if hasRecovery {
		if !recovery.LiveAt(s.clock.MonotonicNano()) {
			return policy.ErrInvalidRecoveryGrant
		}
		if recovery.HistoryID() != s.historyID ||
			recovery.TargetDatasetID() != manifest.DatasetID ||
			recovery.TargetSeq() != manifest.Position.Seq ||
			recovery.TargetDigest() != manifest.Position.Digest ||
			recovery.ContentDigest() != manifest.ContentDigest ||
			recovery.ProofsDigest() != manifest.ProofsDigest ||
			recovery.ManifestDigest() != manifest.ManifestDigest {
			return policy.ErrInvalidRecoveryGrant
		}
	} else {
		if manifest.DatasetID != s.DatasetID() {
			return ErrReplicationDigest
		}
		if manifest.Term != peer.Term() || manifest.LeaderID != peer.PeerID() {
			return errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
		}
	}

	frameBytes := estimateSnapshotHandleBytes(snap)
	sessionBytes := addSaturatingBytes(int64(unsafe.Sizeof(writeEnvelope{})), int64(len(peer.PeerID())))
	if hasRecovery {
		sessionBytes = addSaturatingBytes(sessionBytes, int64(len(recovery.Operator())))
	}
	if frameBytes > s.queue.maxSingleBytes || sessionBytes > s.queue.maxSingleBytes {
		return ErrTooLarge
	}

	s.snapInstallMu.Lock()
	defer s.snapInstallMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closed.Load() {
		return ErrStoreClosed
	}
	if s.fenced.Load() {
		return ErrStoreFenced
	}

	token := s.nextInstallToken.Add(1)
	beginSessionBytes := addSaturatingBytes(int64(unsafe.Sizeof(writeEnvelope{})), int64(len(peer.PeerID())))
	beginEnv := &writeEnvelope{
		kind:          envBeginSnapshotInstall,
		installToken:  token,
		peerGrant:     peer,
		hasRecovery:   hasRecovery,
		allowRollback: hasRecovery && recovery.AllowRollback(),
		sessionBytes:  beginSessionBytes,
		done:          make(chan envelopeResult, 1),
	}
	if err := s.queue.Enqueue(beginEnv); err != nil {
		return err
	}
	var beginRes envelopeResult
	select {
	case beginRes = <-beginEnv.done:
	case <-ctx.Done():
		beginEnv.aborted.Store(true)
		s.enqueueEndSnapshotInstall(token)
		go func() {
			res := <-beginEnv.done
			if res.installBegin != nil && res.installBegin.pinnedRoot != nil {
				_ = s.releaseRoot(res.installBegin.pinnedRoot)
			}
		}()
		return ctx.Err()
	}
	if beginRes.err != nil {
		return beginRes.err
	}
	pinned := beginRes.installBegin
	defer s.releaseRoot(pinned.pinnedRoot)

	commitEnqueued := false
	defer func() {
		if !commitEnqueued {
			s.clearSnapshotInstallSync(token)
		}
	}()

	allowRollback := hasRecovery && recovery.AllowRollback()
	if !allowRollback {
		if manifest.Position.Seq < pinned.pinnedHeadSeq {
			return ErrReplicationSequence
		}
		if manifest.Position.Seq == pinned.pinnedHeadSeq && pinned.pinnedHeadSeq > 0 {
			if !hasRecovery {
				return ErrReplicationSequence
			}
			if manifest.Position.Digest != pinned.pinnedHeadDigest {
				return ErrReplicationDigest
			}
		}
	}

	staged, err := s.stageSnapshotIntoPebble(ctx, snap)
	if err != nil {
		return err
	}
	cleanupStaged := func() {
		_ = deleteDatasetRanges(s.db, staged.stagedPhysDataset)
		_ = deleteProofGenRange(s.db, staged.stagedProofGen)
	}

	if !allowRollback && pinned.pinnedHeadSeq > 0 {
		if err := s.verifyAndPreserveLocalProofsOffWriter(
			ctx,
			pinned.pinnedRoot.snap,
			pinned.pinnedReplMeta,
			pinned.pinnedHeadSeq,
			pinned.pinnedHeadDigest,
			staged,
		); err != nil {
			cleanupStaged()
			return err
		}
	}
	if s.onStageAfterProofs != nil {
		s.onStageAfterProofs()
	}

	staged.cluster = cluster
	staged.installToken = token
	staged.pinnedActiveSeq = pinned.pinnedRoot.seq
	staged.pinnedDatasetID = pinned.pinnedRoot.datasetID
	staged.pinnedPhysicalDataset = pinned.pinnedRoot.physicalDataset
	staged.pinnedLocalHeadSeq = pinned.pinnedHeadSeq
	staged.pinnedLocalHeadDigest = pinned.pinnedHeadDigest
	staged.pinnedProofGen = pinned.pinnedReplMeta.ProofGen

	kind := envInstallSnap
	if hasRecovery {
		kind = envInstallRecoverySnap
	}
	env := &writeEnvelope{
		kind:          kind,
		peerGrant:     peer,
		recoveryGrant: recovery,
		stagedSnap:    staged,
		bytes:         frameBytes,
		sessionBytes:  sessionBytes,
		done:          make(chan envelopeResult, 1),
	}
	if err := s.queue.Enqueue(env); err != nil {
		cleanupStaged()
		return err
	}
	commitEnqueued = true
	select {
	case res := <-env.done:
		return res.err
	case <-ctx.Done():
		staged.aborted.Store(true)
		return ctx.Err()
	}
}

func (s *Store) ReplicationEntry(seq uint64) (codec.ReplicationEntry, bool, error) {
	root := s.pinCurrentRoot()
	if root == nil {
		return codec.ReplicationEntry{}, false, ErrStoreClosed
	}
	defer s.releaseRoot(root)
	raw, closer, err := root.snap.Get(prefix.ReplicationEntryKey(seq))
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.ReplicationEntry{}, false, nil
	}
	if err != nil {
		return codec.ReplicationEntry{}, false, err
	}
	entry, err := codec.DecodeReplicationEntry(raw)
	closer.Close()
	return entry, err == nil, err
}

func (s *Store) ReplicationMeta() (codec.ReplicationMeta, error) {
	root := s.pinCurrentRoot()
	if root == nil {
		return codec.ReplicationMeta{}, ErrStoreClosed
	}
	defer s.releaseRoot(root)
	return loadReplicationMetaReader(root.snap)
}

func datasetReplicatedRanges(physDataset [16]byte) []prefix.KeyRange {
	subs := append([]prefix.SubKindEntry(nil), prefix.SubKindsFor(prefix.DatasetGlobal)...)
	sort.Slice(subs, func(i, j int) bool {
		return subs[i].Kind < subs[j].Kind
	})
	ranges := make([]prefix.KeyRange, 0, len(subs)+3)
	for _, sub := range subs {
		ranges = append(ranges, prefix.DatasetGlobalKindRange(sub.Kind, physDataset))
	}
	ranges = append(ranges,
		prefix.VaultTopDatasetRange(prefix.VaultAuthoritative, physDataset),
		prefix.VaultTopDatasetRange(prefix.VaultDerivedIndex, physDataset),
		prefix.VaultTopDatasetRange(prefix.VaultPrivateState, physDataset),
	)
	return ranges
}

func (s *Store) ExportSnapshot(ctx context.Context) (*VerifiedSnapshot, error) {
	root := s.pinCurrentRoot()
	if root == nil {
		return nil, ErrStoreClosed
	}
	defer s.releaseRoot(root)

	meta, err := loadReplicationMetaReader(root.snap)
	if err != nil {
		return nil, err
	}
	isClustered := root.role != RoleStandalone || meta.Term > 0 || meta.LeaderID != ""
	if isClustered && s.snapshotAuth == nil {
		return nil, ErrSnapshotUnauthenticated
	}
	headSeq, headDigest := durableHeadPosition(meta)

	sf, err := s.stageExportFile()
	if err != nil {
		return nil, err
	}
	cleanupFile := func() {
		sf.abort()
	}

	bw := bufio.NewWriterSize(sf.writer, snapshotBufferBytes)
	if _, err := bw.Write(snapshotStageMagic[:]); err != nil {
		cleanupFile()
		return nil, err
	}
	written := int64(len(snapshotStageMagic))

	kvHasher := sha256.New()
	var entryCount uint64
	var totalBytes uint64
	var lenBuf [8]byte

	ranges := datasetReplicatedRanges(root.physicalDataset)
	needsRewrite := root.physicalDataset != root.datasetID
	for _, rng := range ranges {
		it, err := root.snap.NewIter(&pebble.IterOptions{
			LowerBound: rng.Lower,
			UpperBound: rng.Upper,
		})
		if err != nil {
			cleanupFile()
			return nil, err
		}
		for it.First(); it.Valid(); it.Next() {
			if err := ctx.Err(); err != nil {
				_ = it.Close()
				cleanupFile()
				return nil, err
			}
			k := it.Key()
			if !prefix.SnapshotIncludesKey(k) {
				continue
			}
			outKey := k
			if needsRewrite {
				var ok bool
				outKey, ok = prefix.RewriteKeyDatasetID(k, root.datasetID)
				if !ok {
					_ = it.Close()
					cleanupFile()
					return nil, ErrReplicationDigest
				}
			}
			val := it.Value()
			if len(outKey)+len(val) > codec.MaxSingleRowBytes {
				_ = it.Close()
				cleanupFile()
				return nil, ErrTooLarge
			}
			writeKVToHash(kvHasher, outKey, val)
			binary.BigEndian.PutUint32(lenBuf[0:4], uint32(len(outKey)))
			binary.BigEndian.PutUint32(lenBuf[4:8], uint32(len(val)))
			if _, err := bw.Write(lenBuf[:]); err != nil {
				_ = it.Close()
				cleanupFile()
				return nil, err
			}
			if _, err := bw.Write(outKey); err != nil {
				_ = it.Close()
				cleanupFile()
				return nil, err
			}
			if _, err := bw.Write(val); err != nil {
				_ = it.Close()
				cleanupFile()
				return nil, err
			}
			written += 8 + int64(len(outKey)) + int64(len(val))
			entryCount++
			totalBytes += uint64(len(outKey)) + uint64(len(val))
		}
		iterErr := it.Error()
		closeErr := it.Close()
		if iterErr != nil {
			cleanupFile()
			return nil, iterErr
		}
		if closeErr != nil {
			cleanupFile()
			return nil, closeErr
		}
	}

	if isClustered && headSeq == 0 && entryCount > 0 {
		cleanupFile()
		return nil, ErrUnanchoredStandaloneData
	}

	var kvSum [32]byte
	kvHasher.Sum(kvSum[:0])

	binary.BigEndian.PutUint32(lenBuf[0:4], snapshotStageFooter)
	if _, err := bw.Write(lenBuf[0:4]); err != nil {
		cleanupFile()
		return nil, err
	}
	if _, err := bw.Write(kvSum[:]); err != nil {
		cleanupFile()
		return nil, err
	}
	written += 4 + 32
	proofsOffset := written

	proofCount, proofsSum, lastProofTerm, err := streamSnapshotProofs(ctx, root.snap, meta, headSeq, bw)
	if err != nil {
		cleanupFile()
		return nil, err
	}
	if err := bw.WriteByte(snapshotProofTagFooter); err != nil {
		cleanupFile()
		return nil, err
	}
	if _, err := bw.Write(proofsSum[:]); err != nil {
		cleanupFile()
		return nil, err
	}
	if err := bw.Flush(); err != nil {
		cleanupFile()
		return nil, err
	}
	if err := sf.syncAndClose(); err != nil {
		sf.remove()
		return nil, err
	}

	attestedLeader := root.role == RoleLeader &&
		root.term > 0 &&
		root.leaderID != "" &&
		root.term == meta.Term &&
		root.leaderID == meta.LeaderID

	manifestTerm := meta.Term
	manifestLeaderID := meta.LeaderID
	if isClustered && headSeq > 0 && lastProofTerm < meta.Term && !attestedLeader {
		manifestTerm = lastProofTerm
		manifestLeaderID = ""
	}

	pos := ReplicationPosition{
		Seq:    headSeq,
		Digest: headDigest,
	}
	manifest := SnapshotManifest{
		DatasetID:     root.datasetID,
		HistoryID:     s.historyID,
		Term:          manifestTerm,
		LeaderID:      manifestLeaderID,
		Position:      pos,
		EntryCount:    entryCount,
		TotalBytes:    totalBytes,
		ProofCount:    proofCount,
		ContentDigest: computeSnapshotContentDigest(root.datasetID, s.historyID, pos, entryCount, totalBytes, kvSum),
		ProofsDigest:  computeSnapshotProofsDigest(root.datasetID, s.historyID, pos, proofCount, proofsSum),
	}
	manifest.ManifestDigest = manifest.ComputeManifestDigest()
	if isClustered {
		mac, err := s.snapshotAuth.SignManifest(manifest)
		if err != nil {
			sf.remove()
			return nil, err
		}
		manifest.ManifestMAC = mac
	}
	return &VerifiedSnapshot{
		verified:     true,
		manifest:     manifest,
		fs:           sf.fs,
		stageDir:     sf.stageDir,
		path:         sf.path,
		proofsOffset: proofsOffset,
		cleanup:      true,
	}, nil
}

func streamSnapshotProofs(
	ctx context.Context,
	r pebble.Reader,
	meta codec.ReplicationMeta,
	headSeq uint64,
	bw *bufio.Writer,
) (uint64, [32]byte, uint64, error) {
	proofHasher := sha256.New()
	if headSeq == 0 {
		var emptySum [32]byte
		proofHasher.Sum(emptySum[:0])
		return 0, emptySum, 0, nil
	}

	proofRng := prefix.ReplicationChainProofGenRange(meta.ProofGen)
	pit, err := r.NewIter(&pebble.IterOptions{
		LowerBound: proofRng.Lower,
		UpperBound: proofRng.Upper,
	})
	if err != nil {
		return 0, [32]byte{}, 0, err
	}
	defer func() { _ = pit.Close() }()

	eit, err := r.NewIter(&pebble.IterOptions{
		LowerBound: []byte{prefix.Replication, prefix.KindReplEntry},
		UpperBound: []byte{prefix.Replication, prefix.KindReplChainProof},
	})
	if err != nil {
		return 0, [32]byte{}, 0, err
	}
	defer func() { _ = eit.Close() }()

	nextProof := func(first bool) (codec.ReplicationChainProof, bool, error) {
		var valid bool
		if first {
			valid = pit.First()
		} else {
			valid = pit.Next()
		}
		for valid {
			p, decErr := codec.DecodeReplicationChainProof(pit.Value())
			if decErr != nil {
				return codec.ReplicationChainProof{}, false, decErr
			}
			if p.Seq > 0 && p.Seq <= headSeq {
				return p, true, nil
			}
			if p.Seq > headSeq {
				return codec.ReplicationChainProof{}, false, nil
			}
			valid = pit.Next()
		}
		return codec.ReplicationChainProof{}, false, pit.Error()
	}

	nextEntryProof := func(first bool) (codec.ReplicationChainProof, bool, error) {
		var valid bool
		if first {
			valid = eit.First()
		} else {
			valid = eit.Next()
		}
		for valid {
			e, decErr := codec.DecodeReplicationEntry(eit.Value())
			if decErr != nil {
				return codec.ReplicationChainProof{}, false, decErr
			}
			if e.Seq > 0 && e.Seq <= headSeq {
				return codec.ReplicationChainProof{
					Seq:         e.Seq,
					Term:        e.Term,
					HistoryID:   e.HistoryID,
					PrevDigest:  e.PrevDigest,
					EntryDigest: e.EntryDigest,
				}, true, nil
			}
			if e.Seq > headSeq {
				return codec.ReplicationChainProof{}, false, nil
			}
			valid = eit.Next()
		}
		return codec.ReplicationChainProof{}, false, eit.Error()
	}

	pCur, pOK, err := nextProof(true)
	if err != nil {
		return 0, [32]byte{}, 0, err
	}
	eCur, eOK, err := nextEntryProof(true)
	if err != nil {
		return 0, [32]byte{}, 0, err
	}

	var count uint64
	var lastTerm uint64
	var pBuf [snapshotProofFixedBytes]byte
	for pOK || eOK {
		if err := ctx.Err(); err != nil {
			return 0, [32]byte{}, 0, err
		}
		var emit codec.ReplicationChainProof
		switch {
		case pOK && (!eOK || pCur.Seq < eCur.Seq):
			emit = pCur
			pCur, pOK, err = nextProof(false)
			if err != nil {
				return 0, [32]byte{}, 0, err
			}
		case eOK && (!pOK || eCur.Seq < pCur.Seq):
			emit = eCur
			eCur, eOK, err = nextEntryProof(false)
			if err != nil {
				return 0, [32]byte{}, 0, err
			}
		default:
			emit = pCur
			pCur, pOK, err = nextProof(false)
			if err != nil {
				return 0, [32]byte{}, 0, err
			}
			eCur, eOK, err = nextEntryProof(false)
			if err != nil {
				return 0, [32]byte{}, 0, err
			}
		}
		lastTerm = emit.Term
		encodeFixedProof(&pBuf, emit)
		proofHasher.Write(pBuf[:])
		if err := bw.WriteByte(snapshotProofTagRecord); err != nil {
			return 0, [32]byte{}, 0, err
		}
		if _, err := bw.Write(pBuf[:]); err != nil {
			return 0, [32]byte{}, 0, err
		}
		count++
	}

	if err := pit.Error(); err != nil {
		return 0, [32]byte{}, 0, err
	}
	if err := eit.Error(); err != nil {
		return 0, [32]byte{}, 0, err
	}
	var sum [32]byte
	proofHasher.Sum(sum[:0])
	return count, sum, lastTerm, nil
}

func (s *Store) SetReplicationHalt(ctx context.Context, halt codec.ReplHalt) error {
	if s.closed.Load() {
		return ErrStoreClosed
	}
	if s.fenced.Load() {
		return ErrStoreFenced
	}
	halt.Reason = strings.Clone(halt.Reason)
	halt.PositionKind = strings.Clone(halt.PositionKind)
	halt.LeaderID = strings.Clone(halt.LeaderID)
	haltBytes := int64(unsafe.Sizeof(writeEnvelope{}))
	haltBytes = addSaturatingBytes(haltBytes, int64(len(halt.Reason)))
	haltBytes = addSaturatingBytes(haltBytes, int64(len(halt.PositionKind)))
	haltBytes = addSaturatingBytes(haltBytes, int64(len(halt.LeaderID)))
	env := &writeEnvelope{
		kind:         envSetHalt,
		replHalt:     halt,
		sessionBytes: haltBytes,
		done:         make(chan envelopeResult, 1),
	}
	if err := s.queue.Enqueue(env); err != nil {
		return err
	}
	select {
	case res := <-env.done:
		return res.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Store) writerLoop(ctx context.Context) {
	defer close(s.writerDone)
	for {
		batch, ok := s.queue.PopBatch(ctx)
		if !ok {
			s.queue.DrainRemaining(ErrStoreClosed)
			return
		}
		if s.fenced.Load() {
			for _, env := range batch {
				if env.stagedSnap != nil && s.activeInstallToken == env.stagedSnap.installToken {
					s.installingSnapshot = false
					s.activeInstallToken = 0
				}
				if env.kind == envEndSnapshotInstall && s.activeInstallToken == env.installToken {
					s.installingSnapshot = false
					s.activeInstallToken = 0
				}
				if env.ticket != 0 {
					_ = s.tracker.Complete(env.ticket)
				}
				env.done <- envelopeResult{err: ErrStoreFenced}
			}
			continue
		}
		if len(batch) == 1 && batch[0].kind != envClientCommand {
			s.handleSystemEnvelope(batch[0])
			continue
		}
		s.handleClientBatch(batch)
	}
}

func (s *Store) handleSystemEnvelope(env *writeEnvelope) {
	switch env.kind {
	case envClusterState:
		env.done <- envelopeResult{err: s.syncClusterState(env.cluster.data)}
	case envUpdateRole:
		err := s.updateRole(env.roleFence)
		env.done <- envelopeResult{err: err}
	case envAnchorStandalone:
		pos, err := s.anchorStandaloneBaseline(env.roleFence, env.stagedAnchor)
		env.done <- envelopeResult{pos: pos, err: err}
	case envReplicaApply:
		pos, err := s.applyReplicaEntry(env.peerGrant, env.replEntry, env.cluster)
		env.done <- envelopeResult{pos: pos, err: err}
	case envBeginSnapshotInstall:
		res, err := s.beginSnapshotInstall(env)
		env.done <- envelopeResult{installBegin: res, err: err}
	case envEndSnapshotInstall:
		s.endSnapshotInstall(env.installToken)
		env.done <- envelopeResult{}
	case envInstallSnap:
		err := s.commitStagedSnapshot(env.peerGrant, policy.RecoveryGrant{}, false, env.stagedSnap)
		env.done <- envelopeResult{err: err}
	case envInstallRecoverySnap:
		err := s.commitStagedSnapshot(env.peerGrant, env.recoveryGrant, true, env.stagedSnap)
		env.done <- envelopeResult{err: err}
	case envSetHalt:
		err := s.persistReplicationHalt(env.replHalt)
		env.done <- envelopeResult{err: err}
	}
}

func (s *Store) beginSnapshotInstall(env *writeEnvelope) (*snapshotInstallBeginResult, error) {
	if env.aborted.Load() {
		return nil, context.Canceled
	}
	if s.installingSnapshot {
		return nil, ErrInstallInProgress
	}
	baseRoot := s.pinCurrentRoot()
	if baseRoot == nil {
		return nil, ErrStoreClosed
	}

	localHeadSeq, localHeadDigest := durableHeadPosition(s.replMeta)
	unanchoredStandalone := baseRoot.seq > 0 && localHeadSeq == 0
	allowRollback := env.hasRecovery && env.allowRollback

	if unanchoredStandalone {
		if !env.hasRecovery || !allowRollback {
			_ = s.releaseRoot(baseRoot)
			return nil, ErrUnanchoredStandaloneData
		}
		switch s.roleFence.Role {
		case RoleFollower:
			if !s.followerAuthorized(s.roleFence, env.peerGrant) {
				_ = s.releaseRoot(baseRoot)
				return nil, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
			}
		case RoleUnknown, RoleStandalone:
			if !env.peerGrant.LiveAt(s.clock.MonotonicNano()) || env.peerGrant.HistoryID() != s.historyID || env.peerGrant.Term() == 0 {
				_ = s.releaseRoot(baseRoot)
				return nil, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
			}
		default:
			_ = s.releaseRoot(baseRoot)
			return nil, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
		}
	} else {
		if !s.followerAuthorized(s.roleFence, env.peerGrant) {
			_ = s.releaseRoot(baseRoot)
			return nil, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
		}
	}

	s.installingSnapshot = true
	s.activeInstallToken = env.installToken
	return &snapshotInstallBeginResult{
		pinnedRoot:       baseRoot,
		pinnedReplMeta:   s.replMeta,
		pinnedHeadSeq:    localHeadSeq,
		pinnedHeadDigest: localHeadDigest,
	}, nil
}

func (s *Store) endSnapshotInstall(token uint64) {
	if s.activeInstallToken == token {
		s.installingSnapshot = false
		s.activeInstallToken = 0
	}
}

func (s *Store) syncClusterState(data clusterData) error {
	st := data.State
	m := s.replMeta
	if st.Term < m.Term || st.Head.Seq != m.HeadSeq || st.Head.Digest != m.HeadDigest || data.Retention.Floor.Seq < m.PruneFloor {
		return replication.ErrPosition
	}
	b := s.db.NewBatch()
	defer b.Close()
	if data.Retention.Floor.Seq > m.PruneFloor {
		rng := prefix.ReplicationPruneRange(m.PruneFloor+1, data.Retention.Floor.Seq)
		if err := b.DeleteRange(rng.Lower, rng.Upper, nil); err != nil {
			return err
		}
	}
	if st.Halted {
		halt, err := codec.EncodeReplHalt(codec.ReplHalt{Reason: "unproven_replication_history", PositionKind: "head", LocalSeq: st.Head.Seq, LocalDigest: st.Head.Digest, LeaderID: st.LeaderID, LeaderTerm: st.LeaderTerm, RecordedAtNs: s.clock.NowUnixNano()})
		if err != nil {
			return err
		}
		if err := b.Set(prefix.ReplicationHaltKey(), halt, nil); err != nil {
			return err
		}
	}
	if err := writeClusterData(b, &m, data); err != nil {
		return err
	}
	if err := b.Commit(pebble.Sync); err != nil || s.fenced.Load() {
		s.recordFatal(err)
		return s.fencedError()
	}
	s.replMeta = m
	s.publishRefreshedRoot()
	return nil
}

func (s *Store) persistReplicationHalt(halt codec.ReplHalt) error {
	if halt.RecordedAtNs == 0 {
		halt.RecordedAtNs = s.clock.NowUnixNano()
	}
	enc, err := codec.EncodeReplHalt(halt)
	if err != nil {
		return err
	}
	if err := s.db.Set(prefix.ReplicationHaltKey(), enc, pebble.Sync); err != nil || s.fenced.Load() {
		s.recordFatal(err)
		return s.fencedError()
	}
	return nil
}

func durableHeadPosition(meta codec.ReplicationMeta) (uint64, [32]byte) {
	if meta.AppliedSeq > meta.HeadSeq {
		return meta.AppliedSeq, meta.AppliedDigest
	}
	return meta.HeadSeq, meta.HeadDigest
}

func applyRoleTransition(
	db *pebble.DB,
	clock policy.Clock,
	historyID [16]byte,
	activeSeq uint64,
	currentRole RoleKind,
	replMeta codec.ReplicationMeta,
	fence RoleFence,
	isOpen bool,
	fenceErr func() error,
) (RoleFence, codec.ReplicationMeta, bool, error) {
	fence.LeaderID = strings.Clone(fence.LeaderID)
	var zeroID [16]byte
	var zeroDigest [32]byte
	localHeadSeq, localHeadDigest := durableHeadPosition(replMeta)
	unanchoredStandalone := activeSeq > 0 && localHeadSeq == 0

	switch fence.Role {
	case RoleStandalone:
		if halted, err := dbHasReplicationHalt(db); err != nil {
			return RoleFence{}, replMeta, false, err
		} else if halted {
			return RoleFence{}, replMeta, false, ErrReplicationHalted
		}
		if replMeta.Term > 0 || replMeta.HeadSeq > 0 || replMeta.AppliedSeq > 0 || replMeta.LeaderID != "" {
			return RoleFence{}, replMeta, false, ErrInvalidRequest
		}
		if !isOpen && currentRole != RoleStandalone && currentRole != RoleUnknown {
			return RoleFence{}, replMeta, false, ErrInvalidRequest
		}
		if fence.HistoryID == zeroID {
			fence.HistoryID = historyID
		} else if fence.HistoryID != historyID {
			return RoleFence{}, replMeta, false, ErrReplicationDigest
		}
		return fence, replMeta, false, nil
	case RoleUnknown:
		if fence.HistoryID == zeroID {
			fence.HistoryID = historyID
		} else if fence.HistoryID != historyID {
			return RoleFence{}, replMeta, false, ErrReplicationDigest
		}
		return fence, replMeta, false, nil
	case RoleFollower:
		if unanchoredStandalone {
			return RoleFence{}, replMeta, false, ErrUnanchoredStandaloneData
		}
		if isOpen && fence.HistoryID == zeroID {
			fence.HistoryID = historyID
		}
		if fence.HistoryID != historyID {
			return RoleFence{}, replMeta, false, ErrReplicationDigest
		}
		if !fence.FollowerActive(clock.MonotonicNano()) {
			return RoleFence{}, replMeta, false, ErrNotLeader
		}
		if fence.Term < replMeta.Term {
			return RoleFence{}, replMeta, false, ErrNotLeader
		}
		if fence.Term == replMeta.Term && replMeta.LeaderID != "" && replMeta.LeaderID != fence.LeaderID {
			return RoleFence{}, replMeta, false, ErrNotLeader
		}
		if fence.Term > replMeta.Term || replMeta.LeaderID != fence.LeaderID {
			nextMeta := replMeta
			nextMeta.Term = fence.Term
			nextMeta.LeaderID = fence.LeaderID
			encMeta, err := codec.EncodeReplicationMeta(nextMeta)
			if err != nil {
				return RoleFence{}, replMeta, false, err
			}
			if setErr := db.Set(prefix.ReplicationMetaKey(), encMeta, pebble.Sync); setErr != nil || fenceErr() != nil {
				return RoleFence{}, replMeta, false, joinFenceErr(setErr, fenceErr())
			}
			if !fence.FollowerActive(clock.MonotonicNano()) {
				return RoleFence{}, nextMeta, true, ErrNotLeader
			}
			return fence, nextMeta, true, nil
		}
		return fence, replMeta, false, nil
	case RoleLeader:
		if unanchoredStandalone {
			return RoleFence{}, replMeta, false, ErrUnanchoredStandaloneData
		}
		if halted, err := dbHasReplicationHalt(db); err != nil || halted {
			return RoleFence{}, replMeta, false, ErrReplicationHalted
		}
		if isOpen && fence.HistoryID == zeroID {
			fence.HistoryID = historyID
		}
		if fence.HistoryID != historyID {
			return RoleFence{}, replMeta, false, ErrReplicationDigest
		}
		if !fence.LeaderActive(clock.MonotonicNano()) {
			return RoleFence{}, replMeta, false, ErrNotLeader
		}
		if fence.Term < replMeta.Term {
			return RoleFence{}, replMeta, false, ErrNotLeader
		}
		if fence.Term == replMeta.Term && replMeta.LeaderID != "" && replMeta.LeaderID != fence.LeaderID {
			return RoleFence{}, replMeta, false, ErrNotLeader
		}
		if localHeadSeq > 0 {
			if fence.ProvenHeadSeq != localHeadSeq {
				return RoleFence{}, replMeta, false, ErrReplicationSequence
			}
			if fence.ProvenHeadDigest != localHeadDigest {
				return RoleFence{}, replMeta, false, ErrReplicationDigest
			}
		} else {
			if fence.ProvenHeadSeq != 0 {
				return RoleFence{}, replMeta, false, ErrReplicationSequence
			}
			if fence.ProvenHeadDigest != zeroDigest {
				return RoleFence{}, replMeta, false, ErrReplicationDigest
			}
		}
		nextMeta := replMeta
		nextMeta.Term = fence.Term
		nextMeta.LeaderID = fence.LeaderID
		nextMeta.HeadSeq = localHeadSeq
		nextMeta.HeadDigest = localHeadDigest
		if nextMeta == replMeta {
			return fence, replMeta, false, nil
		}
		encMeta, err := codec.EncodeReplicationMeta(nextMeta)
		if err != nil {
			return RoleFence{}, replMeta, false, err
		}
		if setErr := db.Set(prefix.ReplicationMetaKey(), encMeta, pebble.Sync); setErr != nil || fenceErr() != nil {
			return RoleFence{}, replMeta, false, joinFenceErr(setErr, fenceErr())
		}
		if !fence.LeaderActive(clock.MonotonicNano()) {
			return RoleFence{}, nextMeta, true, ErrNotLeader
		}
		return fence, nextMeta, true, nil
	default:
		return RoleFence{}, replMeta, false, ErrInvalidRequest
	}
}

func (s *Store) updateRole(fence RoleFence) error {
	if s.installingSnapshot && (fence.Role == RoleLeader || fence.Role == RoleStandalone) {
		return ErrInstallInProgress
	}
	s.pubMu.Lock()
	activeSeq := s.currentRoot.seq
	s.pubMu.Unlock()

	nextFence, nextMeta, metaChanged, err := applyRoleTransition(
		s.db,
		s.clock,
		s.historyID,
		activeSeq,
		s.roleFence.Role,
		s.replMeta,
		fence,
		false,
		func() error {
			if s.fenced.Load() {
				return s.fencedError()
			}
			return nil
		},
	)
	if errors.Is(err, ErrStoreFenced) {
		s.recordFatal(err)
		return s.fencedError()
	}
	if err != nil {
		if metaChanged {
			s.replMeta = nextMeta
			s.roleFence = RoleFence{Role: RoleUnknown, HistoryID: s.historyID}
			s.publishRefreshedRoot()
			if s.onAfterRoleRootPublish != nil {
				s.onAfterRoleRootPublish()
			}
		}
		return err
	}
	prevRole, prevTerm, prevLeader := rootAuthorityFromFence(s.roleFence)
	nextRole, nextTerm, nextLeader := rootAuthorityFromFence(nextFence)
	roleChanged := prevRole != nextRole || prevTerm != nextTerm || prevLeader != nextLeader
	if metaChanged {
		s.replMeta = nextMeta
	}
	s.roleFence = nextFence
	if metaChanged || roleChanged {
		s.publishRefreshedRoot()
		if s.onAfterRoleRootPublish != nil {
			s.onAfterRoleRootPublish()
		}
	}
	return nil
}

func (s *Store) anchorStandaloneBaseline(fence RoleFence, staged *stagedAnchorCommit) (ReplicationPosition, error) {
	if staged == nil {
		return ReplicationPosition{}, ErrInvalidRequest
	}
	if s.installingSnapshot {
		return ReplicationPosition{}, ErrInstallInProgress
	}
	if halted, err := dbHasReplicationHalt(s.db); err != nil || halted {
		return ReplicationPosition{}, ErrReplicationHalted
	}
	if s.roleFence.Role != RoleStandalone && s.roleFence.Role != RoleUnknown {
		return ReplicationPosition{}, ErrInvalidRequest
	}
	localHeadSeq, _ := durableHeadPosition(s.replMeta)
	if localHeadSeq != 0 || s.replMeta.Term != 0 || s.replMeta.LeaderID != "" {
		return ReplicationPosition{}, ErrInvalidRequest
	}

	s.pubMu.Lock()
	baseRoot := s.currentRoot
	s.pubMu.Unlock()
	if baseRoot == nil || baseRoot.seq == 0 && fence.Role == RoleLeader {
		return ReplicationPosition{}, ErrInvalidRequest
	}
	if baseRoot.seq != staged.pinnedActiveSeq ||
		baseRoot.datasetID != staged.pinnedDatasetID ||
		baseRoot.physicalDataset != staged.pinnedPhysicalDataset {
		return ReplicationPosition{}, ErrConflict
	}

	var zeroID [16]byte
	cluster := fence.Role == RoleUnknown && s.roleFence.Role == RoleUnknown
	if !cluster && fence.Role != RoleLeader {
		return ReplicationPosition{}, ErrInvalidRequest
	}
	if fence.HistoryID == zeroID {
		fence.HistoryID = s.historyID
	} else if fence.HistoryID != s.historyID {
		return ReplicationPosition{}, ErrReplicationDigest
	}
	if !cluster && !fence.LeaderActive(s.clock.MonotonicNano()) {
		return ReplicationPosition{}, ErrNotLeader
	}

	anchorDigest := staged.anchorDigest
	anchorSeq := uint64(1)
	if cluster {
		anchorSeq = max(anchorSeq, baseRoot.seq)
	}
	nextMeta := s.replMeta
	nextMeta.Term = fence.Term
	nextMeta.LeaderID = fence.LeaderID
	nextMeta.HeadSeq = anchorSeq
	nextMeta.HeadDigest = anchorDigest
	nextMeta.AppliedSeq = anchorSeq
	nextMeta.AppliedDigest = anchorDigest

	encProof, err := codec.EncodeReplicationChainProof(codec.ReplicationChainProof{
		Seq:         anchorSeq,
		Term:        fence.Term,
		HistoryID:   s.historyID,
		EntryDigest: anchorDigest,
	})
	if err != nil {
		return ReplicationPosition{}, err
	}
	batch := s.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(prefix.ReplicationChainProofKey(nextMeta.ProofGen, anchorSeq), encProof, nil); err != nil {
		return ReplicationPosition{}, err
	}
	if cluster {
		pos := replication.Position{Seq: anchorSeq, Digest: anchorDigest}
		data := clusterData{State: replication.State{Term: fence.Term, Head: pos, Applied: pos, Baseline: pos}, Retention: replication.Retention{Floor: pos}}
		if err := writeClusterData(batch, &nextMeta, data); err != nil {
			return ReplicationPosition{}, err
		}
		if baseRoot.seq == 0 {
			root, err := loadOrInitNodeRoot(s.db, s.datasetID, s.historyID, true)
			if err != nil {
				return ReplicationPosition{}, err
			}
			root.ActiveSeq, root.RootRev = anchorSeq, anchorSeq
			raw, err := codec.EncodeNodeRoot(root)
			if err != nil {
				return ReplicationPosition{}, err
			}
			if err := batch.Set(prefix.NodeRootKey(), raw, nil); err != nil {
				return ReplicationPosition{}, err
			}
		}
	} else if err := writeMeta(batch, nextMeta); err != nil {
		return ReplicationPosition{}, err
	}

	if !cluster && !fence.LeaderActive(s.clock.MonotonicNano()) {
		return ReplicationPosition{}, ErrNotLeader
	}
	if err := batch.Commit(pebble.Sync); err != nil || s.fenced.Load() {
		s.recordFatal(err)
		return ReplicationPosition{}, s.fencedError()
	}
	if !cluster && !fence.LeaderActive(s.clock.MonotonicNano()) {
		s.fenced.Store(true)
		return ReplicationPosition{}, errors.Join(ErrNotLeader, ErrStoreFenced)
	}

	fence.ProvenHeadSeq = anchorSeq
	fence.ProvenHeadDigest = anchorDigest
	s.replMeta = nextMeta
	s.roleFence = fence
	s.publishAtSequence(anchorSeq)
	return ReplicationPosition{Seq: anchorSeq, Digest: anchorDigest}, nil
}

func (s *Store) leaderAuthorityValid(auth RoleFence) bool {
	if auth.Role != RoleLeader {
		return false
	}
	if auth.HistoryID != s.historyID || auth.Term < s.replMeta.Term {
		return false
	}
	if auth.Term == s.replMeta.Term && s.replMeta.LeaderID != "" && s.replMeta.LeaderID != auth.LeaderID {
		return false
	}
	if s.roleFence.Role != auth.Role ||
		s.roleFence.LeaderID != auth.LeaderID ||
		s.roleFence.Term != auth.Term ||
		s.roleFence.HistoryID != auth.HistoryID ||
		s.roleFence.LeaseValidUntilNs != auth.LeaseValidUntilNs {
		return false
	}
	return auth.LeaderActive(s.clock.MonotonicNano())
}

func (s *Store) followerAuthorized(fence RoleFence, peer policy.PeerGrant) bool {
	if fence.HistoryID != s.historyID || peer.Term() < s.replMeta.Term {
		return false
	}
	if peer.Term() == s.replMeta.Term && s.replMeta.LeaderID != "" && s.replMeta.LeaderID != peer.PeerID() {
		return false
	}
	return fence.FollowerAllows(peer, s.clock.MonotonicNano())
}

func replicationOpDecodedBytes(op codec.ReplicationOp) int64 {
	n := int64(unsafe.Sizeof(codec.ReplicationOp{}))
	n = addSaturatingBytes(n, int64(len(op.Key)))
	n = addSaturatingBytes(n, int64(len(op.EndKey)))
	n = addSaturatingBytes(n, int64(len(op.Value)))
	return n
}

func replicationOpWireBytes(op codec.ReplicationOp) int64 {
	n := int64(13)
	n = addSaturatingBytes(n, int64(len(op.Key)))
	n = addSaturatingBytes(n, int64(len(op.EndKey)))
	n = addSaturatingBytes(n, int64(len(op.Value)))
	return n
}

func scratchExceedsSingleRowLimit(scratch *cmdScratch) bool {
	for _, op := range scratch.ops {
		if op.Kind == codec.ReplOpSet && len(op.Key)+len(op.Value) > codec.MaxSingleRowBytes {
			return true
		}
	}
	return false
}

func scratchReplicatedOpSizes(scratch *cmdScratch) (decodedBytes int64, wireBytes int64) {
	for _, op := range scratch.ops {
		replicated := false
		switch op.Kind {
		case codec.ReplOpSet, codec.ReplOpDelete:
			replicated = prefix.ReplicatedKey(op.Key)
		case codec.ReplOpDeleteRange:
			replicated = prefix.ValidateReplicatedRange(op.Key, op.EndKey) == nil
		}
		if !replicated {
			continue
		}
		decodedBytes = addSaturatingBytes(decodedBytes, replicationOpDecodedBytes(op))
		wireBytes = addSaturatingBytes(wireBytes, replicationOpWireBytes(op))
	}
	return decodedBytes, wireBytes
}

func rewriteReplicationOpsDataset(ops []codec.ReplicationOp, fromDataset, toDataset [16]byte) ([]codec.ReplicationOp, error) {
	if fromDataset == toDataset || len(ops) == 0 {
		out := make([]codec.ReplicationOp, len(ops))
		copy(out, ops)
		return out, nil
	}
	out := make([]codec.ReplicationOp, len(ops))
	for i, op := range ops {
		switch op.Kind {
		case codec.ReplOpSet, codec.ReplOpDelete:
			k, ok := prefix.RewriteKeyDatasetID(op.Key, toDataset)
			if !ok {
				return nil, ErrReplicationDigest
			}
			op.Key = k
			out[i] = op
		case codec.ReplOpDeleteRange:
			lo, hi, err := prefix.RewriteRangeDatasetID(op.Key, op.EndKey, fromDataset, toDataset)
			if err != nil {
				return nil, err
			}
			op.Key = lo
			op.EndKey = hi
			out[i] = op
		default:
			return nil, ErrInvalidRequest
		}
	}
	return out, nil
}

func (s *Store) handleClientBatch(envelopes []*writeEnvelope) {
	remaining := envelopes
	for len(remaining) > 0 {
		if s.fenced.Load() {
			s.failBatch(remaining, s.fencedError())
			return
		}
		consumed := s.handleClientBatchChunk(remaining)
		if consumed <= 0 {
			return
		}
		remaining = remaining[consumed:]
	}
}

func (s *Store) handleClientBatchChunk(envelopes []*writeEnvelope) int {
	local := localCommand(envelopes[0].prepared.preparedKind())
	for i, env := range envelopes {
		if localCommand(env.prepared.preparedKind()) != local {
			envelopes = envelopes[:i]
			break
		}
	}
	if halted, err := dbHasReplicationHalt(s.db); err != nil || halted {
		s.failBatch(envelopes, ErrReplicationHalted)
		return len(envelopes)
	}
	auth := s.roleFence
	if !local && auth.Role != RoleStandalone && !s.leaderAuthorityValid(auth) {
		s.failBatch(envelopes, ErrNotLeader)
		return len(envelopes)
	}

	s.pubMu.Lock()
	baseRoot := s.currentRoot
	s.pubMu.Unlock()

	workingIncarnations := copyIDMap(baseRoot.vaultIncarnations)
	workingNames := copyNameMap(baseRoot.vaultNames)
	dirtyRetired := make(map[retiredPageKey]*codec.RetiredBitmapPage)
	clearedScopes := make(map[prefix.Scope]bool)

	indexedBatch := s.db.NewIndexedBatch()
	defer indexedBatch.Close()

	maxFollowerDecoded := s.queue.maxSingleBytes
	baseDecoded := int64(unsafe.Sizeof(codec.ReplicationEntry{}))
	const baseWire int64 = 108
	const maxWire int64 = int64(codec.MaxPayloadLen)

	nowNs := s.clock.NowUnixNano()
	outcomes := make([]envelopeResult, len(envelopes))
	var replOps []codec.ReplicationOp
	cumDecoded := baseDecoded
	cumWire := baseWire
	succeeded := 0
	consumed := len(envelopes)

	for i, env := range envelopes {
		scratch := newCmdScratch(indexedBatch)
		res, err := s.executeCommand(scratch, env.grant, env.prepared, nowNs, baseRoot.datasetID, baseRoot.physicalDataset, workingIncarnations)
		if err != nil {
			if errors.Is(err, codec.ErrPayloadTooLarge) {
				err = ErrTooLarge
			}
			outcomes[i] = envelopeResult{err: err}
			continue
		}
		if env.prepared.preparedKind() == cmdDomain && len(scratch.ops) == 0 {
			outcomes[i].commit = Commit{Ticket: env.ticket, Seq: baseRoot.seq, Result: res}
			if env.cluster != nil {
				outcomes[i].err = replication.ErrNoOp
			}
			continue
		}
		if local && !scratch.localOnly() {
			outcomes[i] = envelopeResult{err: ErrInvalidRequest}
			continue
		}
		if scratchExceedsSingleRowLimit(scratch) {
			outcomes[i] = envelopeResult{err: ErrTooLarge}
			continue
		}
		if !local && auth.Role == RoleLeader {
			cmdDecoded, cmdWire := scratchReplicatedOpSizes(scratch)
			if addSaturatingBytes(baseDecoded, cmdDecoded) > maxFollowerDecoded || addSaturatingBytes(baseWire, cmdWire) > maxWire {
				outcomes[i] = envelopeResult{err: ErrTooLarge}
				continue
			}
			if succeeded > 0 && (addSaturatingBytes(cumDecoded, cmdDecoded) > maxFollowerDecoded || addSaturatingBytes(cumWire, cmdWire) > maxWire) {
				consumed = i
				break
			}
			cumDecoded = addSaturatingBytes(cumDecoded, cmdDecoded)
			cumWire = addSaturatingBytes(cumWire, cmdWire)
		}
		ops, err := scratch.FlushTo(indexedBatch)
		if err != nil {
			outcomes[i] = envelopeResult{err: err}
			continue
		}
		replOps = append(replOps, ops...)
		for name := range scratch.removedNames {
			delete(workingNames, name)
		}
		for k, v := range scratch.newIncarnations {
			if v == [16]byte{} {
				delete(workingIncarnations, k)
				continue
			}
			workingIncarnations[k] = v
		}
		for k, v := range scratch.vaultNames {
			workingNames[k] = v
		}
		for sc := range scratch.clearedScopes {
			clearedScopes[sc] = true
			for rpk := range dirtyRetired {
				if rpk.Scope == sc {
					delete(dirtyRetired, rpk)
				}
			}
		}
		for rpk, pg := range scratch.dirtyRetiredPages {
			dirtyRetired[rpk] = pg
		}
		succeeded++
		outcomes[i] = envelopeResult{
			commit: Commit{
				Ticket: env.ticket,
				Result: res,
			},
		}
	}

	chunk := envelopes[:consumed]
	if succeeded == 0 {
		if !local && auth.Role == RoleLeader && !s.leaderAuthorityValid(auth) {
			s.failBatch(chunk, ErrNotLeader)
			return consumed
		}
		if err := chunk[0].cluster.check(); err != nil {
			s.failBatch(chunk, err)
			return consumed
		}
		for i, env := range chunk {
			_ = s.tracker.Complete(env.ticket)
			env.done <- outcomes[i]
		}
		return consumed
	}

	nextSeq := baseRoot.seq
	if !local {
		nextSeq++
	}
	nextReplMeta := s.replMeta
	cluster := chunk[0].cluster

	if !local && auth.Role == RoleLeader {
		if !s.leaderAuthorityValid(auth) {
			s.failBatch(chunk, ErrNotLeader)
			return consumed
		}
		logicalOps, err := rewriteReplicationOpsDataset(replOps, baseRoot.physicalDataset, baseRoot.datasetID)
		if err != nil {
			s.failBatch(chunk, err)
			return consumed
		}
		entrySeq := max(nextReplMeta.HeadSeq, nextReplMeta.AppliedSeq) + 1
		if entrySeq > nextSeq {
			nextSeq = entrySeq
		}
		prevDigest := nextReplMeta.HeadDigest
		if nextReplMeta.HeadSeq < nextReplMeta.AppliedSeq {
			prevDigest = nextReplMeta.AppliedDigest
		}
		entry := codec.ReplicationEntry{
			Seq:         entrySeq,
			Term:        auth.Term,
			HistoryID:   auth.HistoryID,
			TimestampNs: nowNs,
			PrevDigest:  prevDigest,
			Ops:         logicalOps,
		}
		entry.EntryDigest = entry.ComputeEntryDigest()
		if replicationEntryFrameBytes(entry) > maxFollowerDecoded {
			s.failBatch(chunk, ErrTooLarge)
			return consumed
		}
		encEntry, err := codec.EncodeReplicationEntry(entry)
		if err != nil {
			if errors.Is(err, codec.ErrPayloadTooLarge) {
				err = ErrTooLarge
			}
			s.failBatch(chunk, err)
			return consumed
		}
		if err := indexedBatch.Set(prefix.ReplicationEntryKey(entrySeq), encEntry, nil); err != nil {
			s.failBatch(chunk, err)
			return consumed
		}
		encProof, err := codec.EncodeReplicationChainProof(codec.ReplicationChainProof{
			Seq:         entrySeq,
			Term:        auth.Term,
			HistoryID:   auth.HistoryID,
			PrevDigest:  prevDigest,
			EntryDigest: entry.EntryDigest,
		})
		if err != nil {
			s.failBatch(chunk, err)
			return consumed
		}
		if err := indexedBatch.Set(prefix.ReplicationChainProofKey(nextReplMeta.ProofGen, entrySeq), encProof, nil); err != nil {
			s.failBatch(chunk, err)
			return consumed
		}
		nextReplMeta.Term = auth.Term
		nextReplMeta.LeaderID = auth.LeaderID
		nextReplMeta.HeadSeq = entrySeq
		nextReplMeta.HeadDigest = entry.EntryDigest
		if err := writeEntryMeta(indexedBatch, &nextReplMeta, cluster, entry, len(encEntry)); err != nil {
			s.failBatch(chunk, err)
			return consumed
		}
	}

	for scope := range clearedScopes {
		if err := deleteLocalScope(indexedBatch, baseRoot.datasetID, scope.VaultID, scope.IncarnationID); err != nil {
			s.failBatch(chunk, err)
			return consumed
		}
	}
	if !local {
		nodeRoot := codec.NodeRoot{
			Format:          2,
			MinReader:       2,
			ActiveDataset:   baseRoot.datasetID,
			PhysicalDataset: baseRoot.physicalDataset,
			ActiveSeq:       nextSeq,
			HistoryID:       s.historyID,
			RootRev:         nextSeq,
		}
		encRoot, err := codec.EncodeNodeRoot(nodeRoot)
		if err != nil {
			s.failBatch(chunk, err)
			return consumed
		}
		if err := indexedBatch.Set(prefix.NodeRootKey(), encRoot, nil); err != nil {
			s.failBatch(chunk, err)
			return consumed
		}
	}
	if !local && auth.Role == RoleLeader && !s.leaderAuthorityValid(auth) {
		s.failBatch(chunk, ErrNotLeader)
		return consumed
	}

	if err := cluster.check(); err != nil {
		s.failBatch(chunk, err)
		return consumed
	}
	if err := indexedBatch.Commit(pebble.Sync); err != nil || s.fenced.Load() {
		s.recordFatal(err)
		s.failBatch(envelopes, s.fencedError())
		return len(envelopes)
	}

	if !local && auth.Role == RoleLeader && !s.leaderAuthorityValid(auth) {
		s.failBatch(envelopes, s.fenceAfterSync(cluster))
		return len(envelopes)
	}

	s.replMeta = nextReplMeta

	newRetiredPages := baseRoot.retiredPages
	if len(dirtyRetired) > 0 || len(clearedScopes) > 0 {
		nextMap := make(map[retiredPageKey]codec.RetiredBitmapPage, len(baseRoot.retiredPages)+len(dirtyRetired))
		for k, v := range baseRoot.retiredPages {
			if clearedScopes[k.Scope] {
				continue
			}
			nextMap[k] = v
		}
		for k, pg := range dirtyRetired {
			if pg == nil {
				delete(nextMap, k)
			} else {
				nextMap[k] = *pg
			}
		}
		newRetiredPages = nextMap
	}

	newSnap := s.db.NewSnapshot()
	newRoot := &snapshotRoot{
		snap:              newSnap,
		cacheGen:          baseRoot.cacheGen,
		datasetID:         baseRoot.datasetID,
		physicalDataset:   baseRoot.physicalDataset,
		seq:               nextSeq,
		policyRev:         baseRoot.policyRev,
		spaceRev:          nextSpaceRev(baseRoot.spaceRev, replOps),
		contradictsRev:    baseRoot.contradictsRev.apply(replOps, workingIncarnations),
		vaultIncarnations: workingIncarnations,
		vaultNames:        workingNames,
		retiredPages:      newRetiredPages,
		refs:              1,
	}
	s.publishRoot(newRoot)

	for i, env := range chunk {
		if outcomes[i].err == nil {
			outcomes[i].commit.Seq = nextSeq
		}
		_ = s.tracker.Complete(env.ticket)
		env.done <- outcomes[i]
	}
	return consumed
}

func (s *Store) applyReplicaEntry(peer policy.PeerGrant, entry codec.ReplicationEntry, cluster *clusterWrite) (ReplicationPosition, error) {
	candidate := s.roleFence
	if cluster != nil {
		state := cluster.data.State
		if state.Term != peer.Term() || state.LeaderTerm != peer.Term() || state.LeaderID != peer.PeerID() || state.HistoryID != peer.HistoryID() {
			return ReplicationPosition{}, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
		}
		candidate = RoleFence{
			Role: RoleFollower, Term: peer.Term(), LeaderID: peer.PeerID(),
			HistoryID: peer.HistoryID(), LeaseValidUntilNs: peer.ValidUntilMonoNs(), LeaseCheck: peer.LiveAt,
		}
	}
	if !s.followerAuthorized(candidate, peer) {
		return ReplicationPosition{}, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
	}
	if halted, err := dbHasReplicationHalt(s.db); err != nil || halted {
		return ReplicationPosition{}, ErrReplicationHalted
	}

	s.pubMu.Lock()
	baseRoot := s.currentRoot
	s.pubMu.Unlock()

	localHeadSeq, localHeadDigest := durableHeadPosition(s.replMeta)
	if baseRoot.seq > 0 && localHeadSeq == 0 {
		return ReplicationPosition{}, ErrUnanchoredStandaloneData
	}

	if peer.HistoryID() != entry.HistoryID || entry.HistoryID != s.historyID {
		return ReplicationPosition{}, ErrReplicationDigest
	}
	if entry.Term == 0 || entry.Term > peer.Term() {
		return ReplicationPosition{}, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
	}
	if entry.EntryDigest != entry.ComputeEntryDigest() {
		return ReplicationPosition{}, ErrReplicationDigest
	}
	if entry.Seq == 0 {
		return ReplicationPosition{}, ErrReplicationSequence
	}

	if entry.Seq <= localHeadSeq {
		retained, found, err := s.lookupRetainedDigest(entry.Seq)
		if err != nil {
			return ReplicationPosition{}, err
		}
		if !found {
			return ReplicationPosition{}, ErrReplicationSequence
		}
		if retained != entry.EntryDigest {
			if !s.followerAuthorized(candidate, peer) {
				return ReplicationPosition{}, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
			}
			haltErr := s.persistReplicationHalt(codec.ReplHalt{
				Reason:       "divergent_entry_conflicts_with_durable_head",
				PositionKind: "head",
				LocalSeq:     localHeadSeq,
				LocalDigest:  localHeadDigest,
				LeaderID:     peer.PeerID(),
				LeaderTerm:   peer.Term(),
				RecordedAtNs: s.clock.NowUnixNano(),
			})
			if haltErr != nil {
				return ReplicationPosition{}, haltErr
			}
			return ReplicationPosition{}, errors.Join(ErrReplicationHalted, ErrReplicationDigest)
		}
		if entry.Seq <= s.replMeta.AppliedSeq {
			if !s.followerAuthorized(candidate, peer) {
				return ReplicationPosition{}, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
			}
			return ReplicationPosition{Seq: entry.Seq, Digest: retained}, nil
		}
		if entry.Seq != s.replMeta.AppliedSeq+1 {
			return ReplicationPosition{}, ErrReplicationSequence
		}
		if entry.PrevDigest != s.replMeta.AppliedDigest {
			return ReplicationPosition{}, ErrReplicationDigest
		}
		nextMeta := s.replMeta
		nextTerm := max(nextMeta.Term, peer.Term(), entry.Term)
		if nextTerm > nextMeta.Term || nextMeta.LeaderID == "" {
			nextMeta.LeaderID = peer.PeerID()
		}
		nextMeta.Term = nextTerm
		nextMeta.AppliedSeq = entry.Seq
		nextMeta.AppliedDigest = retained
		encMeta, err := codec.EncodeReplicationMeta(nextMeta)
		if err != nil {
			return ReplicationPosition{}, err
		}
		if !s.followerAuthorized(candidate, peer) {
			return ReplicationPosition{}, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
		}
		if err := cluster.check(); err != nil {
			return ReplicationPosition{}, err
		}
		if err := s.db.Set(prefix.ReplicationMetaKey(), encMeta, pebble.Sync); err != nil || s.fenced.Load() {
			s.recordFatal(err)
			return ReplicationPosition{}, s.fencedError()
		}
		if !s.followerAuthorized(candidate, peer) {
			return ReplicationPosition{}, s.fenceAfterSync(cluster)
		}
		s.roleFence = candidate
		s.replMeta = nextMeta
		s.publishRefreshedRoot()
		return ReplicationPosition{Seq: nextMeta.AppliedSeq, Digest: nextMeta.AppliedDigest}, nil
	}

	if entry.Seq != localHeadSeq+1 {
		return ReplicationPosition{}, ErrReplicationSequence
	}
	if entry.PrevDigest != localHeadDigest {
		if localHeadSeq > 0 {
			if !s.followerAuthorized(candidate, peer) {
				return ReplicationPosition{}, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
			}
			haltErr := s.persistReplicationHalt(codec.ReplHalt{
				Reason:       "divergent_prev_digest_from_durable_head",
				PositionKind: "head",
				LocalSeq:     localHeadSeq,
				LocalDigest:  localHeadDigest,
				LeaderID:     peer.PeerID(),
				LeaderTerm:   peer.Term(),
				RecordedAtNs: s.clock.NowUnixNano(),
			})
			if haltErr != nil {
				return ReplicationPosition{}, haltErr
			}
			return ReplicationPosition{}, errors.Join(ErrReplicationHalted, ErrReplicationDigest)
		}
		return ReplicationPosition{}, ErrReplicationDigest
	}

	workingIncarnations := copyIDMap(baseRoot.vaultIncarnations)
	workingNames := copyNameMap(baseRoot.vaultNames)
	var workingRetired map[retiredPageKey]codec.RetiredBitmapPage
	cloneRetired := func() map[retiredPageKey]codec.RetiredBitmapPage {
		if workingRetired == nil {
			workingRetired = make(map[retiredPageKey]codec.RetiredBitmapPage, len(baseRoot.retiredPages)+4)
			for k, v := range baseRoot.retiredPages {
				workingRetired[k] = v
			}
		}
		return workingRetired
	}

	batch := s.db.NewBatch()
	defer batch.Close()

	needsRewrite := baseRoot.physicalDataset != baseRoot.datasetID
	var maxAppliedVecSeq uint64
	for _, op := range entry.Ops {
		switch op.Kind {
		case codec.ReplOpSet:
			if len(op.Key)+len(op.Value) > codec.MaxSingleRowBytes {
				return ReplicationPosition{}, ErrTooLarge
			}
			if err := validateSpaceRow(op.Key, op.Value, baseRoot.datasetID, codec.ValidateReplicatedKeyAndEnvelope); err != nil {
				return ReplicationPosition{}, err
			}
			physKey := op.Key
			if needsRewrite {
				var ok bool
				physKey, ok = prefix.RewriteKeyDatasetID(op.Key, baseRoot.physicalDataset)
				if !ok {
					return ReplicationPosition{}, ErrReplicationDigest
				}
			}
			if err := batch.Set(physKey, op.Value, nil); err != nil {
				return ReplicationPosition{}, err
			}
			if seq := extractVectorSeqFromKV(physKey, op.Value); seq > maxAppliedVecSeq {
				maxAppliedVecSeq = seq
			}
			if err := applyIncrementalSet(physKey, op.Value, baseRoot.physicalDataset, workingIncarnations, workingNames, cloneRetired); err != nil {
				return ReplicationPosition{}, err
			}
		case codec.ReplOpDelete:
			if err := prefix.ValidateReplicatedKey(op.Key); err != nil {
				return ReplicationPosition{}, err
			}
			dsID, ok := prefix.KeyDatasetID(op.Key)
			if !ok || dsID != baseRoot.datasetID {
				return ReplicationPosition{}, ErrReplicationDigest
			}
			physKey := op.Key
			if needsRewrite {
				physKey, ok = prefix.RewriteKeyDatasetID(op.Key, baseRoot.physicalDataset)
				if !ok {
					return ReplicationPosition{}, ErrReplicationDigest
				}
			}
			if err := batch.Delete(physKey, nil); err != nil {
				return ReplicationPosition{}, err
			}
			applyIncrementalDelete(physKey, baseRoot.physicalDataset, workingIncarnations, workingNames, cloneRetired)
		case codec.ReplOpDeleteRange:
			physLo, physHi, err := prefix.RewriteRangeDatasetID(op.Key, op.EndKey, baseRoot.datasetID, baseRoot.physicalDataset)
			if err != nil {
				return ReplicationPosition{}, err
			}
			if err := batch.DeleteRange(physLo, physHi, nil); err != nil {
				return ReplicationPosition{}, err
			}
			curRetired := baseRoot.retiredPages
			if workingRetired != nil {
				curRetired = workingRetired
			}
			applyIncrementalDeleteRange(physLo, physHi, baseRoot.physicalDataset, workingIncarnations, workingNames, curRetired, cloneRetired)
		default:
			return ReplicationPosition{}, ErrInvalidRequest
		}
	}

	if err := dropRetiredImages(batch, baseRoot, baseRoot.datasetID, workingIncarnations); err != nil {
		return ReplicationPosition{}, err
	}
	encEntry, err := codec.EncodeReplicationEntry(entry)
	if err != nil {
		return ReplicationPosition{}, err
	}
	if err := batch.Set(prefix.ReplicationEntryKey(entry.Seq), encEntry, nil); err != nil {
		return ReplicationPosition{}, err
	}
	encProof, err := codec.EncodeReplicationChainProof(codec.ReplicationChainProof{
		Seq:         entry.Seq,
		Term:        entry.Term,
		HistoryID:   entry.HistoryID,
		PrevDigest:  entry.PrevDigest,
		EntryDigest: entry.EntryDigest,
	})
	if err != nil {
		return ReplicationPosition{}, err
	}
	if err := batch.Set(prefix.ReplicationChainProofKey(s.replMeta.ProofGen, entry.Seq), encProof, nil); err != nil {
		return ReplicationPosition{}, err
	}

	nextMeta := s.replMeta
	nextTerm := max(nextMeta.Term, peer.Term(), entry.Term)
	if nextTerm > nextMeta.Term || nextMeta.LeaderID == "" {
		nextMeta.LeaderID = peer.PeerID()
	}
	nextMeta.Term = nextTerm
	nextMeta.AppliedSeq = entry.Seq
	nextMeta.AppliedDigest = entry.EntryDigest
	nextMeta.HeadSeq = entry.Seq
	nextMeta.HeadDigest = entry.EntryDigest
	if err := writeEntryMeta(batch, &nextMeta, cluster, entry, len(encEntry)); err != nil {
		return ReplicationPosition{}, err
	}
	nextSeq := max(baseRoot.seq+1, entry.Seq)
	encRoot, err := codec.EncodeNodeRoot(codec.NodeRoot{
		Format:          2,
		MinReader:       2,
		ActiveDataset:   baseRoot.datasetID,
		PhysicalDataset: baseRoot.physicalDataset,
		ActiveSeq:       nextSeq,
		HistoryID:       s.historyID,
		RootRev:         nextSeq,
	})
	if err != nil {
		return ReplicationPosition{}, err
	}
	if err := batch.Set(prefix.NodeRootKey(), encRoot, nil); err != nil {
		return ReplicationPosition{}, err
	}

	if !s.followerAuthorized(candidate, peer) {
		return ReplicationPosition{}, errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
	}

	if err := cluster.check(); err != nil {
		return ReplicationPosition{}, err
	}
	if err := batch.Commit(pebble.Sync); err != nil || s.fenced.Load() {
		s.recordFatal(err)
		return ReplicationPosition{}, s.fencedError()
	}

	if !s.followerAuthorized(candidate, peer) {
		return ReplicationPosition{}, s.fenceAfterSync(cluster)
	}

	s.roleFence = candidate
	s.replMeta = nextMeta
	if maxAppliedVecSeq > 0 {
		s.advanceVecSeqCounter(maxAppliedVecSeq)
	}

	nextRetired := baseRoot.retiredPages
	if workingRetired != nil {
		nextRetired = workingRetired
	}
	newSnap := s.db.NewSnapshot()
	s.publishRoot(&snapshotRoot{
		snap:              newSnap,
		cacheGen:          baseRoot.cacheGen,
		datasetID:         baseRoot.datasetID,
		physicalDataset:   baseRoot.physicalDataset,
		seq:               nextSeq,
		policyRev:         baseRoot.policyRev,
		spaceRev:          nextSpaceRev(baseRoot.spaceRev, entry.Ops),
		contradictsRev:    baseRoot.contradictsRev.apply(entry.Ops, workingIncarnations),
		vaultIncarnations: workingIncarnations,
		vaultNames:        workingNames,
		retiredPages:      nextRetired,
		refs:              1,
	})

	return ReplicationPosition{Seq: nextMeta.AppliedSeq, Digest: nextMeta.AppliedDigest}, nil
}

func (s *Store) commitStagedSnapshot(
	peer policy.PeerGrant,
	recovery policy.RecoveryGrant,
	hasRecovery bool,
	staged *stagedSnapshotCommit,
) error {
	if staged == nil {
		return ErrReplicationDigest
	}
	defer func() {
		if s.activeInstallToken == staged.installToken {
			s.installingSnapshot = false
			s.activeInstallToken = 0
		}
	}()
	cleanupStaged := func() {
		_ = deleteDatasetRanges(s.db, staged.stagedPhysDataset)
		_ = deleteProofGenRange(s.db, staged.stagedProofGen)
	}
	if staged.aborted.Load() {
		cleanupStaged()
		return context.Canceled
	}

	s.pubMu.Lock()
	baseRoot := s.currentRoot
	s.pubMu.Unlock()
	if baseRoot == nil {
		cleanupStaged()
		return ErrStoreClosed
	}

	localHeadSeq, localHeadDigest := durableHeadPosition(s.replMeta)
	if baseRoot.seq != staged.pinnedActiveSeq ||
		baseRoot.datasetID != staged.pinnedDatasetID ||
		baseRoot.physicalDataset != staged.pinnedPhysicalDataset ||
		localHeadSeq != staged.pinnedLocalHeadSeq ||
		localHeadDigest != staged.pinnedLocalHeadDigest ||
		s.replMeta.ProofGen != staged.pinnedProofGen {
		cleanupStaged()
		return ErrConflict
	}

	unanchoredStandalone := baseRoot.seq > 0 && localHeadSeq == 0
	allowRollback := hasRecovery && recovery.AllowRollback()
	standaloneReplace := false

	if unanchoredStandalone {
		if !hasRecovery || !allowRollback {
			cleanupStaged()
			return ErrUnanchoredStandaloneData
		}
		switch s.roleFence.Role {
		case RoleFollower:
			if !s.followerAuthorized(s.roleFence, peer) {
				cleanupStaged()
				return errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
			}
		case RoleUnknown, RoleStandalone:
			if !peer.LiveAt(s.clock.MonotonicNano()) || peer.HistoryID() != s.historyID || peer.Term() == 0 {
				cleanupStaged()
				return errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
			}
			standaloneReplace = true
		default:
			cleanupStaged()
			return errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
		}
	} else {
		if !s.followerAuthorized(s.roleFence, peer) {
			cleanupStaged()
			return errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
		}
	}

	if s.snapshotAuth == nil {
		cleanupStaged()
		return ErrSnapshotUnauthenticated
	}
	manifest := staged.manifest
	if err := validateSnapshotManifestHeader(manifest); err != nil {
		cleanupStaged()
		return err
	}
	if err := s.snapshotAuth.VerifyManifest(manifest); err != nil {
		cleanupStaged()
		return err
	}
	if peer.HistoryID() != s.historyID || manifest.HistoryID != s.historyID {
		cleanupStaged()
		return ErrReplicationDigest
	}

	if hasRecovery {
		if !recovery.LiveAt(s.clock.MonotonicNano()) {
			cleanupStaged()
			return policy.ErrInvalidRecoveryGrant
		}
		if recovery.HistoryID() != s.historyID ||
			recovery.TargetDatasetID() != manifest.DatasetID ||
			recovery.TargetSeq() != manifest.Position.Seq ||
			recovery.TargetDigest() != manifest.Position.Digest ||
			recovery.ContentDigest() != manifest.ContentDigest ||
			recovery.ProofsDigest() != manifest.ProofsDigest ||
			recovery.ManifestDigest() != manifest.ManifestDigest {
			cleanupStaged()
			return policy.ErrInvalidRecoveryGrant
		}
	} else {
		if manifest.DatasetID != s.datasetID {
			cleanupStaged()
			return ErrReplicationDigest
		}
		if manifest.Term != peer.Term() || manifest.LeaderID != peer.PeerID() {
			cleanupStaged()
			return errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
		}
	}

	if !allowRollback {
		if manifest.Position.Seq < localHeadSeq {
			cleanupStaged()
			return ErrReplicationSequence
		}
		if manifest.Position.Seq == localHeadSeq && localHeadSeq > 0 {
			if !hasRecovery {
				cleanupStaged()
				return ErrReplicationSequence
			}
			if manifest.Position.Digest != localHeadDigest {
				cleanupStaged()
				return ErrReplicationDigest
			}
		}
	}

	oldPhysDataset := baseRoot.physicalDataset
	oldProofGen := s.replMeta.ProofGen

	batch := s.db.NewBatch()
	defer batch.Close()

	retainedImages := staged.vaultIncarnations
	if allowRollback {
		retainedImages = nil
	}
	if err := dropRetiredImages(batch, baseRoot, manifest.DatasetID, retainedImages); err != nil {
		cleanupStaged()
		return err
	}
	if hasRecovery && recovery.ClearHalt() {
		if err := batch.Delete(prefix.ReplicationHaltKey(), nil); err != nil {
			cleanupStaged()
			return err
		}
	}
	if allowRollback || staged.cluster != nil {
		if err := batch.DeleteRange([]byte{prefix.Replication, prefix.KindReplEntry}, []byte{prefix.Replication, prefix.KindReplChainProof}, nil); err != nil {
			cleanupStaged()
			return err
		}
	}

	nextMeta := s.replMeta
	if peer.Term() > nextMeta.Term || nextMeta.LeaderID == "" {
		nextMeta.LeaderID = peer.PeerID()
	}
	nextMeta.Term = max(nextMeta.Term, peer.Term())
	nextMeta.AppliedSeq = manifest.Position.Seq
	nextMeta.AppliedDigest = manifest.Position.Digest
	nextMeta.HeadSeq = manifest.Position.Seq
	nextMeta.HeadDigest = manifest.Position.Digest
	nextMeta.ProofGen = staged.stagedProofGen
	if staged.cluster != nil {
		if err := writeClusterData(batch, &nextMeta, staged.cluster.data); err != nil {
			cleanupStaged()
			return err
		}
	} else if err := writeMeta(batch, nextMeta); err != nil {
		cleanupStaged()
		return err
	}
	encRoot, err := codec.EncodeNodeRoot(codec.NodeRoot{
		Format:          2,
		MinReader:       2,
		ActiveDataset:   manifest.DatasetID,
		PhysicalDataset: staged.stagedPhysDataset,
		ActiveSeq:       manifest.Position.Seq,
		HistoryID:       s.historyID,
		RootRev:         max(baseRoot.seq+1, manifest.Position.Seq),
	})
	if err != nil {
		cleanupStaged()
		return err
	}
	if err := batch.Set(prefix.NodeRootKey(), encRoot, nil); err != nil {
		cleanupStaged()
		return err
	}

	checkAuthority := func() bool {
		if standaloneReplace {
			return peer.LiveAt(s.clock.MonotonicNano())
		}
		return s.followerAuthorized(s.roleFence, peer)
	}
	if !checkAuthority() {
		cleanupStaged()
		return errors.Join(ErrNotLeader, policy.ErrInvalidPeerGrant)
	}
	if hasRecovery && !recovery.LiveAt(s.clock.MonotonicNano()) {
		cleanupStaged()
		return policy.ErrInvalidRecoveryGrant
	}

	if err := batch.Commit(pebble.Sync); err != nil || s.fenced.Load() {
		s.recordFatal(err)
		return s.fencedError()
	}

	if !checkAuthority() {
		return s.fenceAfterSync(staged.cluster)
	}
	if hasRecovery && !recovery.LiveAt(s.clock.MonotonicNano()) {
		s.fenced.Store(true)
		return errors.Join(policy.ErrInvalidRecoveryGrant, ErrStoreFenced)
	}

	s.pubMu.Lock()
	s.datasetID = manifest.DatasetID
	s.physicalDataset = staged.stagedPhysDataset
	s.pubMu.Unlock()
	s.replMeta = nextMeta
	if standaloneReplace && s.roleFence.Role == RoleStandalone {
		s.roleFence = RoleFence{Role: RoleUnknown, HistoryID: s.historyID}
	}
	if staged.maxVecSeq > 0 {
		s.advanceVecSeqCounter(staged.maxVecSeq)
	}
	s.cacheGen++

	incarnations := staged.vaultIncarnations
	if incarnations == nil {
		incarnations = make(map[[16]byte][16]byte)
	}
	names := staged.vaultNames
	if names == nil {
		names = make(map[string][16]byte)
	}
	retiredPages := staged.retiredPages
	if retiredPages == nil {
		retiredPages = make(map[retiredPageKey]codec.RetiredBitmapPage)
	}

	newSnap := s.db.NewSnapshot()
	s.publishRoot(&snapshotRoot{
		snap:              newSnap,
		cacheGen:          s.cacheGen,
		datasetID:         manifest.DatasetID,
		physicalDataset:   staged.stagedPhysDataset,
		seq:               manifest.Position.Seq,
		spaceRev:          baseRoot.spaceRev + 1,
		contradictsRev:    baseRoot.contradictsRev.reset(incarnations),
		vaultIncarnations: incarnations,
		vaultNames:        names,
		retiredPages:      retiredPages,
		refs:              1,
	})

	if oldPhysDataset != staged.stagedPhysDataset {
		_ = deleteDatasetRanges(s.db, oldPhysDataset)
	}
	if oldProofGen != staged.stagedProofGen {
		_ = deleteProofGenRange(s.db, oldProofGen)
	}
	return nil
}

func (s *Store) verifyAndPreserveLocalProofsOffWriter(
	ctx context.Context,
	pinnedSnap *pebble.Snapshot,
	pinnedMeta codec.ReplicationMeta,
	localHeadSeq uint64,
	localHeadDigest [32]byte,
	staged *stagedSnapshotCommit,
) error {
	rawHead, closer, err := s.db.Get(prefix.ReplicationChainProofKey(staged.stagedProofGen, localHeadSeq))
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return ErrReplicationDigest
		}
		return err
	}
	headProof, decErr := codec.DecodeReplicationChainProof(rawHead)
	_ = closer.Close()
	if decErr != nil {
		return decErr
	}
	if headProof.Seq != localHeadSeq || headProof.HistoryID != s.historyID || headProof.EntryDigest != localHeadDigest {
		return ErrReplicationDigest
	}

	chunkLimit := snapshotInstallChunkBytes
	if chunkLimit <= 0 {
		chunkLimit = defaultSnapshotChunkBytes
	}
	copyBatch := s.db.NewBatch()
	defer func() {
		if copyBatch != nil {
			_ = copyBatch.Close()
		}
	}()
	flushCopy := func(sync bool) error {
		if copyBatch.Count() == 0 {
			return nil
		}
		opt := pebble.NoSync
		if sync {
			opt = pebble.Sync
		}
		if err := copyBatch.Commit(opt); err != nil || s.fenced.Load() {
			s.recordFatal(err)
			return s.fencedError()
		}
		if err := copyBatch.Close(); err != nil {
			copyBatch = nil
			return err
		}
		copyBatch = s.db.NewBatch()
		return nil
	}

	localProofRng := prefix.ReplicationChainProofGenRange(pinnedMeta.ProofGen)
	pit, err := pinnedSnap.NewIter(&pebble.IterOptions{
		LowerBound: localProofRng.Lower,
		UpperBound: localProofRng.Upper,
	})
	if err != nil {
		return err
	}
	defer func() { _ = pit.Close() }()

	eit, err := pinnedSnap.NewIter(&pebble.IterOptions{
		LowerBound: []byte{prefix.Replication, prefix.KindReplEntry},
		UpperBound: []byte{prefix.Replication, prefix.KindReplChainProof},
	})
	if err != nil {
		return err
	}
	defer func() { _ = eit.Close() }()

	stagedProofRng := prefix.ReplicationChainProofGenRange(staged.stagedProofGen)
	sit, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: stagedProofRng.Lower,
		UpperBound: stagedProofRng.Upper,
	})
	if err != nil {
		return err
	}
	defer func() { _ = sit.Close() }()

	nextProof := func(it *pebble.Iterator, first bool) (codec.ReplicationChainProof, bool, error) {
		var valid bool
		if first {
			valid = it.First()
		} else {
			valid = it.Next()
		}
		for valid {
			p, decErr := codec.DecodeReplicationChainProof(it.Value())
			if decErr != nil {
				return codec.ReplicationChainProof{}, false, decErr
			}
			if p.Seq == 0 {
				valid = it.Next()
				continue
			}
			if p.Seq > localHeadSeq {
				return codec.ReplicationChainProof{}, false, nil
			}
			return p, true, nil
		}
		return codec.ReplicationChainProof{}, false, it.Error()
	}

	nextEntry := func(first bool) (codec.ReplicationChainProof, bool, error) {
		var valid bool
		if first {
			valid = eit.First()
		} else {
			valid = eit.Next()
		}
		for valid {
			le, decErr := codec.DecodeReplicationEntry(eit.Value())
			if decErr != nil {
				return codec.ReplicationChainProof{}, false, decErr
			}
			if le.Seq == 0 {
				valid = eit.Next()
				continue
			}
			if le.Seq > localHeadSeq {
				return codec.ReplicationChainProof{}, false, nil
			}
			return codec.ReplicationChainProof{
				Seq:         le.Seq,
				Term:        le.Term,
				HistoryID:   le.HistoryID,
				PrevDigest:  le.PrevDigest,
				EntryDigest: le.EntryDigest,
			}, true, nil
		}
		return codec.ReplicationChainProof{}, false, eit.Error()
	}

	pCur, pOK, err := nextProof(pit, true)
	if err != nil {
		return err
	}
	eCur, eOK, err := nextEntry(true)
	if err != nil {
		return err
	}
	sCur, sOK, err := nextProof(sit, true)
	if err != nil {
		return err
	}

	var checked uint64
	for pOK || eOK {
		if checked&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		checked++
		if s.onVerifyProofStep != nil {
			s.onVerifyProofStep(checked)
		}

		var lp codec.ReplicationChainProof
		switch {
		case pOK && (!eOK || pCur.Seq < eCur.Seq):
			lp = pCur
			pCur, pOK, err = nextProof(pit, false)
			if err != nil {
				return err
			}
		case eOK && (!pOK || eCur.Seq < pCur.Seq):
			lp = eCur
			eCur, eOK, err = nextEntry(false)
			if err != nil {
				return err
			}
		default:
			if pCur != eCur {
				return ErrReplicationDigest
			}
			lp = pCur
			pCur, pOK, err = nextProof(pit, false)
			if err != nil {
				return err
			}
			eCur, eOK, err = nextEntry(false)
			if err != nil {
				return err
			}
		}

		if lp.HistoryID != s.historyID {
			return ErrReplicationDigest
		}

		for sOK && sCur.Seq < lp.Seq {
			sCur, sOK, err = nextProof(sit, false)
			if err != nil {
				return err
			}
		}
		if sOK && sCur.Seq == lp.Seq {
			if sCur != lp {
				return ErrReplicationDigest
			}
			continue
		}
		if lp.Seq >= staged.firstProofSeq {
			return ErrReplicationDigest
		}
		enc, err := codec.EncodeReplicationChainProof(lp)
		if err != nil {
			return err
		}
		key := prefix.ReplicationChainProofKey(staged.stagedProofGen, lp.Seq)
		if len(key)+len(enc)+32 > chunkLimit {
			return ErrTooLarge
		}
		if copyBatch.Count() > 0 && copyBatch.Len()+len(key)+len(enc)+32 > chunkLimit {
			if err := flushCopy(false); err != nil {
				return err
			}
		}
		if err := copyBatch.Set(key, enc, nil); err != nil {
			return err
		}
	}

	if err := pit.Error(); err != nil {
		return err
	}
	if err := eit.Error(); err != nil {
		return err
	}
	if err := sit.Error(); err != nil {
		return err
	}
	return flushCopy(true)
}

func (s *Store) failBatch(envelopes []*writeEnvelope, err error) {
	for _, env := range envelopes {
		_ = s.tracker.Complete(env.ticket)
		env.done <- envelopeResult{err: err}
	}
}

func (s *Store) pinCurrentRoot() *snapshotRoot {
	s.pubMu.Lock()
	root := s.currentRoot
	if root != nil {
		root.refs++
	}
	s.pubMu.Unlock()
	return root
}

func (s *Store) publishRefreshedRoot() { s.publishAtSequence(0) }
func (s *Store) publishAtSequence(seq uint64) {
	s.pubMu.Lock()
	base := s.currentRoot
	s.pubMu.Unlock()
	if base == nil {
		return
	}
	s.publishRoot(&snapshotRoot{
		snap:              s.db.NewSnapshot(),
		cacheGen:          base.cacheGen,
		datasetID:         base.datasetID,
		physicalDataset:   base.physicalDataset,
		seq:               max(seq, base.seq),
		policyRev:         base.policyRev,
		spaceRev:          base.spaceRev,
		contradictsRev:    base.contradictsRev,
		vaultIncarnations: base.vaultIncarnations,
		vaultNames:        base.vaultNames,
		retiredPages:      base.retiredPages,
		refs:              1,
	})
}

func (s *Store) publishRoot(next *snapshotRoot) {
	next.role, next.term, next.leaderID = rootAuthorityFromFence(s.roleFence)
	var shouldCloseSnap *pebble.Snapshot
	s.pubMu.Lock()
	old := s.currentRoot
	s.currentRoot = next
	s.activeRoots++
	if old != nil {
		old.refs--
		if old.refs == 0 {
			shouldCloseSnap = old.snap
		}
	}
	s.pubMu.Unlock()
	if shouldCloseSnap != nil {
		_ = s.closeSnapshotAndRelease(shouldCloseSnap)
	}
}

func (s *Store) releaseRoot(root *snapshotRoot) error {
	if root == nil {
		return nil
	}
	var shouldCloseSnap *pebble.Snapshot
	s.pubMu.Lock()
	root.refs--
	if root.refs == 0 {
		shouldCloseSnap = root.snap
	}
	s.pubMu.Unlock()
	if shouldCloseSnap != nil {
		return s.closeSnapshotAndRelease(shouldCloseSnap)
	}
	return nil
}

func (s *Store) closeSnapshotAndRelease(snap *pebble.Snapshot) error {
	if snap != nil {
		_ = snap.Close()
	}
	var shouldCloseDB bool
	s.pubMu.Lock()
	s.activeRoots--
	if s.dbCloseRequested && s.activeRoots == 0 && !s.dbClosing {
		s.dbClosing = true
		shouldCloseDB = true
	}
	s.pubMu.Unlock()
	if shouldCloseDB {
		err := s.db.Close()
		s.dbCloseErr = err
		close(s.dbClosedCh)
		return err
	}
	return nil
}

func (s *Store) nextVectorSeq() uint64 {
	return s.vecSeqCounter.Add(1)
}

func (s *Store) advanceVecSeqCounter(seq uint64) {
	for {
		cur := s.vecSeqCounter.Load()
		if seq <= cur {
			return
		}
		if s.vecSeqCounter.CompareAndSwap(cur, seq) {
			return
		}
	}
}

func (s *Store) lookupRetainedDigest(seq uint64) ([32]byte, bool, error) {
	if raw, closer, err := s.db.Get(prefix.ReplicationEntryKey(seq)); err == nil {
		entry, decErr := codec.DecodeReplicationEntry(raw)
		_ = closer.Close()
		if decErr != nil {
			return [32]byte{}, false, decErr
		}
		return entry.EntryDigest, true, nil
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return [32]byte{}, false, err
	}
	if raw, closer, err := s.db.Get(prefix.ReplicationChainProofKey(s.replMeta.ProofGen, seq)); err == nil {
		proof, decErr := codec.DecodeReplicationChainProof(raw)
		_ = closer.Close()
		if decErr != nil {
			return [32]byte{}, false, decErr
		}
		return proof.EntryDigest, true, nil
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return [32]byte{}, false, err
	}
	if seq == s.replMeta.HeadSeq && seq > 0 {
		return s.replMeta.HeadDigest, true, nil
	}
	if seq == s.replMeta.AppliedSeq && seq > 0 {
		return s.replMeta.AppliedDigest, true, nil
	}
	return [32]byte{}, false, nil
}

func dbHasReplicationHalt(r pebble.Reader) (bool, error) {
	_, closer, err := r.Get(prefix.ReplicationHaltKey())
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, closer.Close()
}

func extractVectorSeqFromKV(key, val []byte) uint64 {
	if len(key) < 50 {
		return 0
	}
	switch key[0] {
	case prefix.VaultDerivedIndex:
		switch key[49] {
		case prefix.KindIdxOrderedVectorDelta:
			if _, _, seq, _, err := prefix.ParseOrderedVectorDeltaKey(key); err == nil {
				return seq
			}
		case prefix.KindIdxChangedVectorDelta:
			if d, err := codec.DecodeChangedVectorDelta(val); err == nil {
				return d.VectorSeq
			}
		}
	case prefix.VaultAuthoritative:
		if key[49] == prefix.KindAuthVector {
			if vec, err := codec.DecodeVector(val); err == nil {
				return vec.VectorSeq
			}
		}
	}
	return 0
}

func applyIncrementalSet(
	key, val []byte,
	datasetID [16]byte,
	incarnations map[[16]byte][16]byte,
	names map[string][16]byte,
	cloneRetired func() map[retiredPageKey]codec.RetiredBitmapPage,
) error {
	switch key[0] {
	case prefix.DatasetGlobal:
		if len(key) >= 2 && key[1] == prefix.KindGlobalVaultByName {
			dsID, _, err := prefix.ParseGlobalVaultByNameKey(key)
			if err == nil && dsID == datasetID {
				reg, decErr := codec.DecodeVaultRegistration(val)
				if decErr != nil {
					return decErr
				}
				incarnations[reg.VaultID] = reg.IncarnationID
				names[reg.Name] = reg.VaultID
			}
		}
	case prefix.VaultDerivedIndex:
		if len(key) == 58 && key[49] == prefix.KindIdxRetiredBitmapPage {
			scope, pageIdx, err := prefix.ParseRetiredBitmapPageKey(key)
			if err == nil {
				page, decErr := codec.DecodeRetiredBitmapPage(val)
				if decErr != nil {
					return decErr
				}
				cloneRetired()[retiredPageKey{Scope: scope, Page: pageIdx}] = page
			}
		}
	}
	return nil
}

func applyIncrementalDelete(
	key []byte,
	datasetID [16]byte,
	incarnations map[[16]byte][16]byte,
	names map[string][16]byte,
	cloneRetired func() map[retiredPageKey]codec.RetiredBitmapPage,
) {
	switch key[0] {
	case prefix.DatasetGlobal:
		if len(key) >= 2 && key[1] == prefix.KindGlobalVaultByName {
			dsID, name, err := prefix.ParseGlobalVaultByNameKey(key)
			if err == nil && dsID == datasetID {
				if vid, ok := names[name]; ok {
					delete(incarnations, vid)
					delete(names, name)
				}
			}
		}
	case prefix.VaultDerivedIndex:
		if len(key) == 58 && key[49] == prefix.KindIdxRetiredBitmapPage {
			scope, pageIdx, err := prefix.ParseRetiredBitmapPageKey(key)
			if err == nil {
				delete(cloneRetired(), retiredPageKey{Scope: scope, Page: pageIdx})
			}
		}
	}
}

func applyIncrementalDeleteRange(
	lower, upper []byte,
	datasetID [16]byte,
	incarnations map[[16]byte][16]byte,
	names map[string][16]byte,
	baseRetired map[retiredPageKey]codec.RetiredBitmapPage,
	cloneRetired func() map[retiredPageKey]codec.RetiredBitmapPage,
) {
	switch lower[0] {
	case prefix.DatasetGlobal:
		for name, vid := range names {
			k := prefix.GlobalVaultByNameKey(datasetID, name)
			if bytes.Compare(k, lower) >= 0 && bytes.Compare(k, upper) < 0 {
				delete(names, name)
				delete(incarnations, vid)
			}
		}
	case prefix.VaultDerivedIndex:
		var toDelete []retiredPageKey
		for rpk := range baseRetired {
			k := prefix.RetiredBitmapPageKey(rpk.Scope, rpk.Page)
			if bytes.Compare(k, lower) >= 0 && bytes.Compare(k, upper) < 0 {
				toDelete = append(toDelete, rpk)
			}
		}
		if len(toDelete) > 0 {
			m := cloneRetired()
			for _, rpk := range toDelete {
				delete(m, rpk)
			}
		}
	}
}

func loadOrInitNodeRoot(db *pebble.DB, datasetID, historyID [16]byte, mustExist bool) (codec.NodeRoot, error) {
	raw, closer, err := db.Get(prefix.NodeRootKey())
	if err == nil {
		rec, decErr := codec.DecodeNodeRoot(raw)
		closer.Close()
		return rec, decErr
	}
	if mustExist || !errors.Is(err, pebble.ErrNotFound) {
		return codec.NodeRoot{}, err
	}
	rec := codec.NodeRoot{
		Format:          2,
		MinReader:       2,
		ActiveDataset:   datasetID,
		PhysicalDataset: datasetID,
		ActiveSeq:       0,
		HistoryID:       historyID,
		RootRev:         0,
	}
	enc, err := codec.EncodeNodeRoot(rec)
	if err != nil {
		return codec.NodeRoot{}, err
	}
	if err := db.Set(prefix.NodeRootKey(), enc, pebble.Sync); err != nil {
		return codec.NodeRoot{}, errors.Join(ErrStoreFenced, err)
	}
	return rec, nil
}

func loadReplicationMeta(db *pebble.DB) (codec.ReplicationMeta, error) {
	return loadReplicationMetaReader(db)
}

func loadReplicationMetaReader(r pebble.Reader) (codec.ReplicationMeta, error) {
	raw, closer, err := r.Get(prefix.ReplicationMetaKey())
	if errors.Is(err, pebble.ErrNotFound) {
		return codec.ReplicationMeta{}, nil
	}
	if err != nil {
		return codec.ReplicationMeta{}, err
	}
	meta, decErr := codec.DecodeReplicationMeta(raw)
	closer.Close()
	return meta, decErr
}

func scanVaultRegistrations(r pebble.Reader, datasetID [16]byte) (map[[16]byte][16]byte, map[string][16]byte, error) {
	incarnations := make(map[[16]byte][16]byte)
	names := make(map[string][16]byte)
	lo := make([]byte, 2+prefix.ID16Len)
	lo[0] = prefix.DatasetGlobal
	lo[1] = prefix.KindGlobalVaultByName
	copy(lo[2:], datasetID[:])
	it, err := r.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, nil, err
	}
	for it.First(); it.Valid(); it.Next() {
		reg, err := codec.DecodeVaultRegistration(it.Value())
		if err != nil {
			it.Close()
			return nil, nil, err
		}
		incarnations[reg.VaultID] = reg.IncarnationID
		names[reg.Name] = reg.VaultID
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, nil, iterErr
	}
	if closeErr != nil {
		return nil, nil, closeErr
	}
	return incarnations, names, nil
}

func scanRetiredBitmapPagesForVaults(r pebble.Reader, datasetID [16]byte, incarnations map[[16]byte][16]byte) (map[retiredPageKey]codec.RetiredBitmapPage, error) {
	out := make(map[retiredPageKey]codec.RetiredBitmapPage)
	for vid, incID := range incarnations {
		scope := prefix.Scope{DatasetID: datasetID, VaultID: vid, IncarnationID: incID}
		rng := prefix.VaultKindRange(prefix.VaultDerivedIndex, scope, prefix.KindIdxRetiredBitmapPage)
		it, err := r.NewIter(&pebble.IterOptions{
			LowerBound: rng.Lower,
			UpperBound: rng.Upper,
		})
		if err != nil {
			return nil, err
		}
		for it.First(); it.Valid(); it.Next() {
			k := it.Key()
			parsedScope, pageIdx, err := prefix.ParseRetiredBitmapPageKey(k)
			if err != nil {
				continue
			}
			page, err := codec.DecodeRetiredBitmapPage(it.Value())
			if err != nil {
				_ = it.Close()
				return nil, err
			}
			out[retiredPageKey{Scope: parsedScope, Page: pageIdx}] = page
		}
		iterErr := it.Error()
		closeErr := it.Close()
		if iterErr != nil {
			return nil, iterErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return out, nil
}

func scanMaxVectorSeqForVaults(r pebble.Reader, datasetID [16]byte, incarnations map[[16]byte][16]byte) (uint64, error) {
	var maxSeq uint64
	for vid, incID := range incarnations {
		scope := prefix.Scope{DatasetID: datasetID, VaultID: vid, IncarnationID: incID}
		rng := prefix.VaultKindRange(prefix.VaultDerivedIndex, scope, prefix.KindIdxOrderedVectorDelta)
		it, err := r.NewIter(&pebble.IterOptions{
			LowerBound: rng.Lower,
			UpperBound: rng.Upper,
		})
		if err != nil {
			return 0, err
		}
		for it.First(); it.Valid(); it.Next() {
			_, _, seq, _, err := prefix.ParseOrderedVectorDeltaKey(it.Key())
			if err != nil {
				continue
			}
			if seq > maxSeq {
				maxSeq = seq
			}
		}
		iterErr := it.Error()
		closeErr := it.Close()
		if iterErr != nil {
			return 0, iterErr
		}
		if closeErr != nil {
			return 0, closeErr
		}
	}
	return maxSeq, nil
}

func copyIDMap(m map[[16]byte][16]byte) map[[16]byte][16]byte {
	out := make(map[[16]byte][16]byte, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func copyNameMap(m map[string][16]byte) map[string][16]byte {
	out := make(map[string][16]byte, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func replicationEntryFrameBytes(e codec.ReplicationEntry) int64 {
	total := int64(unsafe.Sizeof(e))
	total = addSaturatingBytes(total, mulSaturatingBytes(int64(len(e.Ops)), int64(unsafe.Sizeof(codec.ReplicationOp{}))))
	for _, op := range e.Ops {
		total = addSaturatingBytes(total, int64(len(op.Key)))
		total = addSaturatingBytes(total, int64(len(op.EndKey)))
		total = addSaturatingBytes(total, int64(len(op.Value)))
	}
	return total
}

func cloneReplicationEntry(e codec.ReplicationEntry) codec.ReplicationEntry {
	cp := e
	if len(e.Ops) == 0 {
		cp.Ops = nil
		return cp
	}
	cp.Ops = make([]codec.ReplicationOp, len(e.Ops))
	for i, op := range e.Ops {
		cp.Ops[i] = codec.ReplicationOp{
			Kind:   op.Kind,
			Key:    cloneBytesExact(op.Key),
			EndKey: cloneBytesExact(op.EndKey),
			Value:  cloneBytesExact(op.Value),
		}
	}
	return cp
}

func estimateSnapshotHandleBytes(snap *VerifiedSnapshot) int64 {
	if snap == nil {
		return 0
	}
	total := int64(unsafe.Sizeof(*snap))
	total = addSaturatingBytes(total, int64(len(snap.path)))
	total = addSaturatingBytes(total, int64(len(snap.stageDir)))
	total = addSaturatingBytes(total, int64(len(snap.manifest.LeaderID)))
	return total
}

func joinFenceErr(primary, secondary error) error {
	if primary != nil && secondary != nil {
		return errors.Join(ErrStoreFenced, primary, secondary)
	}
	if primary != nil {
		return errors.Join(ErrStoreFenced, primary)
	}
	if secondary != nil {
		return errors.Join(ErrStoreFenced, secondary)
	}
	return ErrStoreFenced
}

func (s *Store) recordFatal(err error) {
	s.fenced.Store(true)
	if err != nil {
		e := err
		s.fatalErr.CompareAndSwap(nil, &e)
	}
}

func (s *Store) fencedError() error {
	if p := s.fatalErr.Load(); p != nil && *p != nil {
		return errors.Join(ErrStoreFenced, *p)
	}
	return ErrStoreFenced
}

type storeFenceSink struct {
	mu    sync.Mutex
	store *Store
	early error
}

func (f *storeFenceSink) attach(s *Store) {
	f.mu.Lock()
	f.store = s
	early := f.early
	f.mu.Unlock()
	if early != nil {
		s.recordFatal(early)
	}
}

func (f *storeFenceSink) err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.early
}

func (f *storeFenceSink) record(err error) {
	if err == nil {
		return
	}
	f.mu.Lock()
	s := f.store
	if s == nil && f.early == nil {
		f.early = err
	}
	f.mu.Unlock()
	if s != nil {
		s.recordFatal(err)
	}
}

func (f *storeFenceSink) Infof(string, ...any)  {}
func (f *storeFenceSink) Errorf(string, ...any) {}
func (f *storeFenceSink) Fatalf(format string, args ...any) {
	f.record(fmt.Errorf(format, args...))
}
