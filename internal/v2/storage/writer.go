package storage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/scrypster/muninndb/internal/v2/work"
)

type snapshotRoot struct {
	snap              *pebble.Snapshot
	datasetID         [16]byte
	seq               uint64
	policyRev         uint64
	spaceRev          uint64
	vaultIncarnations map[[16]byte][16]byte
	vaultNames        map[string][16]byte
	retiredPages      map[retiredPageKey]codec.RetiredBitmapPage
	refs              int64
}

type Store struct {
	db            *pebble.DB
	clock         policy.Clock
	tracker       *work.Tracker
	datasetID     [16]byte
	historyID     [16]byte
	grantVerifier GrantVerifier
	bodyCache     *bodyCache
	queue         *admissionQueue

	pubMu       sync.Mutex
	currentRoot *snapshotRoot

	fenced   atomic.Bool
	fatalErr atomic.Pointer[error]
	closed   atomic.Bool

	roleFence     RoleFence
	replMeta      codec.ReplicationMeta
	vecSeqCounter atomic.Uint64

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
		Logger: fenceState,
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

	rootRec, err := loadOrInitNodeRoot(db, datasetID, historyID)
	if err != nil {
		db.Close()
		return nil, err
	}
	replMeta, err := loadReplicationMeta(db)
	if err != nil {
		db.Close()
		return nil, err
	}

	snap := db.NewSnapshot()
	incarnations, names, err := scanVaultRegistrations(snap, rootRec.ActiveDataset)
	if err != nil {
		snap.Close()
		db.Close()
		return nil, err
	}
	retiredPages, err := scanRetiredBitmapPages(snap)
	if err != nil {
		snap.Close()
		db.Close()
		return nil, err
	}
	maxVecSeq, err := scanMaxVectorSeq(snap)
	if err != nil {
		snap.Close()
		db.Close()
		return nil, err
	}

	tracker := opts.WorkTracker
	if tracker == nil {
		tracker = work.NewTracker()
	}

	role := opts.InitialRole
	if role.HistoryID == zeroID {
		role.HistoryID = rootRec.HistoryID
	}

	writerCtx, writerCancel := context.WithCancel(context.Background())
	s := &Store{
		db:            db,
		clock:         opts.Clock,
		tracker:       tracker,
		datasetID:     rootRec.ActiveDataset,
		historyID:     rootRec.HistoryID,
		grantVerifier: opts.GrantVerifier,
		bodyCache:     newBodyCache(opts.BodyCacheCapacity),
		queue:         newAdmissionQueue(opts),
		currentRoot: &snapshotRoot{
			snap:              snap,
			datasetID:         rootRec.ActiveDataset,
			seq:               rootRec.ActiveSeq,
			vaultIncarnations: incarnations,
			vaultNames:        names,
			retiredPages:      retiredPages,
			refs:              1,
		},
		roleFence:    role,
		replMeta:     replMeta,
		writerCancel: writerCancel,
		writerDone:   make(chan struct{}),
	}
	s.vecSeqCounter.Store(maxVecSeq)
	fenceState.attach(s)

	go s.writerLoop(writerCtx)
	return s, nil
}

func (s *Store) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.queue.Close()
	<-s.writerDone
	s.writerCancel()

	s.pubMu.Lock()
	root := s.currentRoot
	s.currentRoot = nil
	s.pubMu.Unlock()
	if root != nil {
		s.releaseRoot(root)
	}
	return s.db.Close()
}

func (s *Store) DatasetID() [16]byte        { return s.datasetID }
func (s *Store) HistoryID() [16]byte        { return s.historyID }
func (s *Store) WorkTracker() *work.Tracker { return s.tracker }
func (s *Store) Fenced() bool               { return s.fenced.Load() }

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
	if g.DatasetID() != s.datasetID {
		return nil, policy.ErrPermissionDenied
	}

	root := s.pinCurrentRoot()
	if root == nil {
		return nil, ErrStoreClosed
	}
	incID, ok := root.vaultIncarnations[g.VaultID()]
	if !ok {
		s.releaseRoot(root)
		return nil, ErrVaultNotFound
	}
	var zeroID [16]byte
	if g.Incarnation() != zeroID && g.Incarnation() != incID {
		s.releaseRoot(root)
		return nil, ErrIncarnationMismatch
	}
	return &pinnedView{
		store: s,
		root:  root,
		grant: g,
		scope: prefix.Scope{
			DatasetID:     root.datasetID,
			VaultID:       g.VaultID(),
			IncarnationID: incID,
		},
	}, nil
}

func (s *Store) Submit(ctx context.Context, g policy.Grant, req Prepared) (Commit, error) {
	if req == nil {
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
	nowNs := s.clock.NowUnixNano()
	if err := g.Allows(req.requiredOpClass(), nowNs); err != nil {
		return Commit{}, err
	}
	if g.DatasetID() != s.datasetID {
		return Commit{}, policy.ErrPermissionDenied
	}

	ticket := s.tracker.Admit()
	env := &writeEnvelope{
		kind:     envClientCommand,
		vaultID:  g.VaultID(),
		priority: req.priority(),
		bytes:    req.estimatedBytes(),
		grant:    g,
		prepared: req,
		ticket:   ticket,
		done:     make(chan envelopeResult, 1),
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
	env := &writeEnvelope{
		kind:      envUpdateRole,
		roleFence: fence,
		bytes:     64,
		done:      make(chan envelopeResult, 1),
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

func (s *Store) Apply(ctx context.Context, peer policy.PeerGrant, entry codec.ReplicationEntry) (ReplicationPosition, error) {
	if !peer.Valid() {
		return ReplicationPosition{}, policy.ErrInvalidPeerGrant
	}
	if s.closed.Load() {
		return ReplicationPosition{}, ErrStoreClosed
	}
	if s.fenced.Load() {
		return ReplicationPosition{}, ErrStoreFenced
	}
	env := &writeEnvelope{
		kind:      envReplicaApply,
		peerGrant: peer,
		replEntry: entry,
		bytes:     estimateReplicationBytes(entry),
		done:      make(chan envelopeResult, 1),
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

func (s *Store) InstallSnapshot(ctx context.Context, peer policy.PeerGrant, snap VerifiedSnapshot) error {
	if !peer.Valid() {
		return policy.ErrInvalidPeerGrant
	}
	if s.closed.Load() {
		return ErrStoreClosed
	}
	if s.fenced.Load() {
		return ErrStoreFenced
	}
	env := &writeEnvelope{
		kind:      envInstallSnap,
		peerGrant: peer,
		snapshot:  snap,
		bytes:     128,
		done:      make(chan envelopeResult, 1),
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

func (s *Store) ExportSnapshot(ctx context.Context) (VerifiedSnapshot, error) {
	root := s.pinCurrentRoot()
	if root == nil {
		return VerifiedSnapshot{}, ErrStoreClosed
	}
	defer s.releaseRoot(root)

	meta, err := loadReplicationMetaReader(root.snap)
	if err != nil {
		return VerifiedSnapshot{}, err
	}
	it, err := root.snap.NewIter(nil)
	if err != nil {
		return VerifiedSnapshot{}, err
	}
	var entries []KV
	for it.First(); it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			it.Close()
			return VerifiedSnapshot{}, err
		}
		k := it.Key()
		if !prefix.SnapshotIncludesKey(k) {
			continue
		}
		kCopy := make([]byte, len(k))
		copy(kCopy, k)
		vCopy := make([]byte, len(it.Value()))
		copy(vCopy, it.Value())
		entries = append(entries, KV{Key: kCopy, Value: vCopy})
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return VerifiedSnapshot{}, iterErr
	}
	if closeErr != nil {
		return VerifiedSnapshot{}, closeErr
	}
	return VerifiedSnapshot{
		Position: ReplicationPosition{
			Seq:    meta.HeadSeq,
			Digest: meta.HeadDigest,
		},
		Entries: entries,
	}, nil
}

func (s *Store) SetReplicationHalt(ctx context.Context, halt codec.ReplHalt) error {
	if s.closed.Load() {
		return ErrStoreClosed
	}
	if s.fenced.Load() {
		return ErrStoreFenced
	}
	env := &writeEnvelope{
		kind:     envSetHalt,
		replHalt: halt,
		bytes:    128,
		done:     make(chan envelopeResult, 1),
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
	case envUpdateRole:
		s.roleFence = env.roleFence
		env.done <- envelopeResult{}
	case envReplicaApply:
		pos, err := s.applyReplicaEntry(env.peerGrant, env.replEntry)
		env.done <- envelopeResult{pos: pos, err: err}
	case envInstallSnap:
		err := s.installVerifiedSnapshot(env.peerGrant, env.snapshot)
		env.done <- envelopeResult{err: err}
	case envSetHalt:
		enc, err := codec.EncodeReplHalt(env.replHalt)
		if err == nil {
			err = s.db.Set(prefix.ReplicationHaltKey(), enc, pebble.Sync)
		}
		env.done <- envelopeResult{err: err}
	}
}

func (s *Store) handleClientBatch(envelopes []*writeEnvelope) {
	nowMono := s.clock.MonotonicNano()
	if s.roleFence.Role != RoleStandalone {
		if !s.roleFence.LeaderActive(nowMono) {
			for _, env := range envelopes {
				_ = s.tracker.Complete(env.ticket)
				env.done <- envelopeResult{err: ErrNotLeader}
			}
			return
		}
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

	nowNs := s.clock.NowUnixNano()
	outcomes := make([]envelopeResult, len(envelopes))
	var replOps []codec.ReplicationOp
	succeeded := 0

	for i, env := range envelopes {
		scratch := newCmdScratch(indexedBatch)
		res, err := s.executeCommand(scratch, env.grant, env.prepared, nowNs, workingIncarnations)
		if err != nil {
			outcomes[i] = envelopeResult{err: err}
			continue
		}
		ops, err := scratch.FlushTo(indexedBatch)
		if err != nil {
			outcomes[i] = envelopeResult{err: err}
			continue
		}
		replOps = append(replOps, ops...)
		for k, v := range scratch.newIncarnations {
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

	if succeeded == 0 {
		for i, env := range envelopes {
			_ = s.tracker.Complete(env.ticket)
			env.done <- outcomes[i]
		}
		return
	}

	nextSeq := baseRoot.seq + 1
	nextReplMeta := s.replMeta

	if s.roleFence.Role == RoleLeader {
		if !s.roleFence.LeaderActive(s.clock.MonotonicNano()) {
			for _, env := range envelopes {
				_ = s.tracker.Complete(env.ticket)
				env.done <- envelopeResult{err: ErrNotLeader}
			}
			return
		}
		entrySeq := nextReplMeta.HeadSeq + 1
		if entrySeq < nextSeq {
			nextSeq = entrySeq
		}
		entry := codec.ReplicationEntry{
			Seq:         entrySeq,
			Term:        s.roleFence.Term,
			HistoryID:   s.roleFence.HistoryID,
			TimestampNs: nowNs,
			PrevDigest:  nextReplMeta.HeadDigest,
			Ops:         replOps,
		}
		entry.EntryDigest = entry.ComputeEntryDigest()
		encEntry, err := codec.EncodeReplicationEntry(entry)
		if err != nil {
			s.failBatch(envelopes, err)
			return
		}
		if err := indexedBatch.Set(prefix.ReplicationEntryKey(entrySeq), encEntry, nil); err != nil {
			s.failBatch(envelopes, err)
			return
		}
		nextReplMeta.Term = s.roleFence.Term
		nextReplMeta.HeadSeq = entrySeq
		nextReplMeta.HeadDigest = entry.EntryDigest
		encMeta, err := codec.EncodeReplicationMeta(nextReplMeta)
		if err != nil {
			s.failBatch(envelopes, err)
			return
		}
		if err := indexedBatch.Set(prefix.ReplicationMetaKey(), encMeta, nil); err != nil {
			s.failBatch(envelopes, err)
			return
		}
	}

	nodeRoot := codec.NodeRoot{
		Format:        2,
		MinReader:     2,
		ActiveDataset: s.datasetID,
		ActiveSeq:     nextSeq,
		HistoryID:     s.historyID,
		RootRev:       nextSeq,
	}
	encRoot, err := codec.EncodeNodeRoot(nodeRoot)
	if err != nil {
		s.failBatch(envelopes, err)
		return
	}
	if err := indexedBatch.Set(prefix.NodeRootKey(), encRoot, nil); err != nil {
		s.failBatch(envelopes, err)
		return
	}

	if s.roleFence.Role == RoleLeader && !s.roleFence.LeaderActive(s.clock.MonotonicNano()) {
		for _, env := range envelopes {
			_ = s.tracker.Complete(env.ticket)
			env.done <- envelopeResult{err: ErrNotLeader}
		}
		return
	}

	if err := indexedBatch.Commit(pebble.Sync); err != nil || s.fenced.Load() {
		s.recordFatal(err)
		fenceErr := s.fencedError()
		for _, env := range envelopes {
			_ = s.tracker.Complete(env.ticket)
			env.done <- envelopeResult{err: fenceErr}
		}
		return
	}

	if s.roleFence.Role == RoleLeader && !s.roleFence.LeaderActive(s.clock.MonotonicNano()) {
		s.fenced.Store(true)
		for _, env := range envelopes {
			_ = s.tracker.Complete(env.ticket)
			env.done <- envelopeResult{err: errors.Join(ErrNotLeader, ErrStoreFenced)}
		}
		return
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
		datasetID:         s.datasetID,
		seq:               nextSeq,
		policyRev:         baseRoot.policyRev,
		spaceRev:          baseRoot.spaceRev,
		vaultIncarnations: workingIncarnations,
		vaultNames:        workingNames,
		retiredPages:      newRetiredPages,
		refs:              1,
	}
	s.publishRoot(newRoot)

	for i, env := range envelopes {
		if outcomes[i].err == nil {
			outcomes[i].commit.Seq = nextSeq
		}
		_ = s.tracker.Complete(env.ticket)
		env.done <- outcomes[i]
	}
}

func (s *Store) applyReplicaEntry(peer policy.PeerGrant, entry codec.ReplicationEntry) (ReplicationPosition, error) {
	if _, closer, err := s.db.Get(prefix.ReplicationHaltKey()); err == nil {
		closer.Close()
		return ReplicationPosition{}, ErrReplicationHalted
	} else if !errors.Is(err, pebble.ErrNotFound) {
		return ReplicationPosition{}, ErrReplicationHalted
	}

	if peer.HistoryID() != entry.HistoryID || entry.HistoryID != s.historyID {
		return ReplicationPosition{}, ErrReplicationDigest
	}
	if entry.Seq != s.replMeta.AppliedSeq+1 {
		return ReplicationPosition{}, ErrReplicationSequence
	}
	if entry.PrevDigest != s.replMeta.AppliedDigest {
		return ReplicationPosition{}, ErrReplicationDigest
	}
	if entry.EntryDigest != entry.ComputeEntryDigest() {
		return ReplicationPosition{}, ErrReplicationDigest
	}

	batch := s.db.NewBatch()
	defer batch.Close()

	for _, op := range entry.Ops {
		if !prefix.ReplicatedKey(op.Key) {
			return ReplicationPosition{}, prefix.ErrInvalidTopLevel
		}
		switch op.Kind {
		case codec.ReplOpSet:
			if err := batch.Set(op.Key, op.Value, nil); err != nil {
				return ReplicationPosition{}, err
			}
		case codec.ReplOpDelete:
			if err := batch.Delete(op.Key, nil); err != nil {
				return ReplicationPosition{}, err
			}
		case codec.ReplOpDeleteRange:
			if err := batch.DeleteRange(op.Key, op.EndKey, nil); err != nil {
				return ReplicationPosition{}, err
			}
		default:
			return ReplicationPosition{}, ErrInvalidRequest
		}
	}

	encEntry, err := codec.EncodeReplicationEntry(entry)
	if err != nil {
		return ReplicationPosition{}, err
	}
	if err := batch.Set(prefix.ReplicationEntryKey(entry.Seq), encEntry, nil); err != nil {
		return ReplicationPosition{}, err
	}

	nextMeta := s.replMeta
	nextMeta.Term = max(nextMeta.Term, entry.Term)
	nextMeta.AppliedSeq = entry.Seq
	nextMeta.AppliedDigest = entry.EntryDigest
	if nextMeta.HeadSeq < entry.Seq {
		nextMeta.HeadSeq = entry.Seq
		nextMeta.HeadDigest = entry.EntryDigest
	}
	encMeta, err := codec.EncodeReplicationMeta(nextMeta)
	if err != nil {
		return ReplicationPosition{}, err
	}
	if err := batch.Set(prefix.ReplicationMetaKey(), encMeta, nil); err != nil {
		return ReplicationPosition{}, err
	}

	s.pubMu.Lock()
	baseSeq := s.currentRoot.seq
	s.pubMu.Unlock()
	nextSeq := max(baseSeq+1, entry.Seq)

	encRoot, err := codec.EncodeNodeRoot(codec.NodeRoot{
		Format:        2,
		MinReader:     2,
		ActiveDataset: s.datasetID,
		ActiveSeq:     nextSeq,
		HistoryID:     s.historyID,
		RootRev:       nextSeq,
	})
	if err != nil {
		return ReplicationPosition{}, err
	}
	if err := batch.Set(prefix.NodeRootKey(), encRoot, nil); err != nil {
		return ReplicationPosition{}, err
	}

	if err := batch.Commit(pebble.Sync); err != nil || s.fenced.Load() {
		s.recordFatal(err)
		return ReplicationPosition{}, s.fencedError()
	}
	s.replMeta = nextMeta

	newSnap := s.db.NewSnapshot()
	incarnations, names, err := scanVaultRegistrations(newSnap, s.datasetID)
	if err != nil {
		newSnap.Close()
		s.fenced.Store(true)
		return ReplicationPosition{}, err
	}
	retiredPages, err := scanRetiredBitmapPages(newSnap)
	if err != nil {
		newSnap.Close()
		s.fenced.Store(true)
		return ReplicationPosition{}, err
	}
	s.publishRoot(&snapshotRoot{
		snap:              newSnap,
		datasetID:         s.datasetID,
		seq:               nextSeq,
		vaultIncarnations: incarnations,
		vaultNames:        names,
		retiredPages:      retiredPages,
		refs:              1,
	})

	return ReplicationPosition{Seq: nextMeta.AppliedSeq, Digest: nextMeta.AppliedDigest}, nil
}

func (s *Store) installVerifiedSnapshot(peer policy.PeerGrant, snap VerifiedSnapshot) error {
	if peer.HistoryID() != s.historyID {
		return ErrReplicationDigest
	}
	for _, kv := range snap.Entries {
		if !prefix.SnapshotIncludesKey(kv.Key) {
			return prefix.ErrInvalidTopLevel
		}
		if len(kv.Key) >= 2 && kv.Key[0] == prefix.Replication && kv.Key[1] == prefix.KindReplHalt {
			return prefix.ErrInvalidTopLevel
		}
	}

	batch := s.db.NewBatch()
	defer batch.Close()

	replicatedPrefixes := []byte{
		prefix.DatasetGlobal,
		prefix.VaultAuthoritative,
		prefix.VaultDerivedIndex,
		prefix.VaultPrivateState,
	}
	for _, top := range replicatedPrefixes {
		lo := []byte{top}
		if err := batch.DeleteRange(lo, prefix.PrefixUpperBound(lo), nil); err != nil {
			return err
		}
	}
	for _, kv := range snap.Entries {
		if len(kv.Key) >= 2 && kv.Key[0] == prefix.Replication && kv.Key[1] == prefix.KindReplMeta {
			continue
		}
		if err := batch.Set(kv.Key, kv.Value, nil); err != nil {
			return err
		}
	}
	if err := batch.Delete(prefix.ReplicationHaltKey(), nil); err != nil {
		return err
	}

	nextMeta := s.replMeta
	nextMeta.AppliedSeq = snap.Position.Seq
	nextMeta.AppliedDigest = snap.Position.Digest
	nextMeta.HeadSeq = snap.Position.Seq
	nextMeta.HeadDigest = snap.Position.Digest
	encMeta, err := codec.EncodeReplicationMeta(nextMeta)
	if err != nil {
		return err
	}
	if err := batch.Set(prefix.ReplicationMetaKey(), encMeta, nil); err != nil {
		return err
	}

	encRoot, err := codec.EncodeNodeRoot(codec.NodeRoot{
		Format:        2,
		MinReader:     2,
		ActiveDataset: s.datasetID,
		ActiveSeq:     snap.Position.Seq,
		HistoryID:     s.historyID,
		RootRev:       snap.Position.Seq,
	})
	if err != nil {
		return err
	}
	if err := batch.Set(prefix.NodeRootKey(), encRoot, nil); err != nil {
		return err
	}

	if err := batch.Commit(pebble.Sync); err != nil || s.fenced.Load() {
		s.recordFatal(err)
		return s.fencedError()
	}
	s.replMeta = nextMeta

	newSnap := s.db.NewSnapshot()
	incarnations, names, err := scanVaultRegistrations(newSnap, s.datasetID)
	if err != nil {
		newSnap.Close()
		s.fenced.Store(true)
		return err
	}
	retiredPages, err := scanRetiredBitmapPages(newSnap)
	if err != nil {
		newSnap.Close()
		s.fenced.Store(true)
		return err
	}
	s.publishRoot(&snapshotRoot{
		snap:              newSnap,
		datasetID:         s.datasetID,
		seq:               snap.Position.Seq,
		vaultIncarnations: incarnations,
		vaultNames:        names,
		retiredPages:      retiredPages,
		refs:              1,
	})
	return nil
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

func (s *Store) publishRoot(next *snapshotRoot) {
	s.pubMu.Lock()
	old := s.currentRoot
	s.currentRoot = next
	var shouldClose *pebble.Snapshot
	if old != nil {
		old.refs--
		if old.refs == 0 {
			shouldClose = old.snap
		}
	}
	s.pubMu.Unlock()
	if shouldClose != nil {
		_ = shouldClose.Close()
	}
}

func (s *Store) releaseRoot(root *snapshotRoot) {
	if root == nil {
		return
	}
	s.pubMu.Lock()
	root.refs--
	var shouldClose *pebble.Snapshot
	if root.refs == 0 {
		shouldClose = root.snap
	}
	s.pubMu.Unlock()
	if shouldClose != nil {
		_ = shouldClose.Close()
	}
}

func (s *Store) nextVectorSeq() uint64 {
	return s.vecSeqCounter.Add(1)
}

func loadOrInitNodeRoot(db *pebble.DB, datasetID, historyID [16]byte) (codec.NodeRoot, error) {
	raw, closer, err := db.Get(prefix.NodeRootKey())
	if err == nil {
		rec, decErr := codec.DecodeNodeRoot(raw)
		closer.Close()
		return rec, decErr
	}
	if !errors.Is(err, pebble.ErrNotFound) {
		return codec.NodeRoot{}, err
	}
	rec := codec.NodeRoot{
		Format:        2,
		MinReader:     2,
		ActiveDataset: datasetID,
		ActiveSeq:     0,
		HistoryID:     historyID,
		RootRev:       0,
	}
	enc, err := codec.EncodeNodeRoot(rec)
	if err != nil {
		return codec.NodeRoot{}, err
	}
	if err := db.Set(prefix.NodeRootKey(), enc, pebble.Sync); err != nil {
		return codec.NodeRoot{}, err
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

func scanRetiredBitmapPages(r pebble.Reader) (map[retiredPageKey]codec.RetiredBitmapPage, error) {
	out := make(map[retiredPageKey]codec.RetiredBitmapPage)
	lo := []byte{prefix.VaultDerivedIndex}
	it, err := r.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return nil, err
	}
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) != 58 || k[49] != prefix.KindIdxRetiredBitmapPage {
			continue
		}
		scope, pageIdx, err := prefix.ParseRetiredBitmapPageKey(k)
		if err != nil {
			continue
		}
		page, err := codec.DecodeRetiredBitmapPage(it.Value())
		if err != nil {
			it.Close()
			return nil, err
		}
		out[retiredPageKey{Scope: scope, Page: pageIdx}] = page
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, iterErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return out, nil
}

func scanMaxVectorSeq(r pebble.Reader) (uint64, error) {
	var maxSeq uint64
	lo := []byte{prefix.VaultDerivedIndex}
	it, err := r.NewIter(&pebble.IterOptions{
		LowerBound: lo,
		UpperBound: prefix.PrefixUpperBound(lo),
	})
	if err != nil {
		return 0, err
	}
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) != 50+prefix.Hash32Len+8+prefix.ID16Len || k[49] != prefix.KindIdxOrderedVectorDelta {
			continue
		}
		_, _, seq, _, err := prefix.ParseOrderedVectorDeltaKey(k)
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

func estimateReplicationBytes(e codec.ReplicationEntry) int64 {
	total := int64(128)
	for _, op := range e.Ops {
		total += int64(16 + len(op.Key) + len(op.EndKey) + len(op.Value))
	}
	return total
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
