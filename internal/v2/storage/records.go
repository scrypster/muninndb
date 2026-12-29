package storage

import (
	"bytes"
	"fmt"
	"math"
	"strings"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

type PreparedPutContradiction = mutation[encodedRow[codec.Contradiction]]

func PreparePutContradiction(v codec.Contradiction) (*PreparedPutContradiction, error) {
	v.A, v.B = orderedPair(v.A, v.B)
	return putRow(cmdDomain, prefix.ContradictionKey(prefix.Scope{}, v.A, v.B), v, codec.EncodeContradiction)
}

type PreparedPutPASTransition = mutation[encodedRow[codec.PASTransition]]

func PreparePutPASTransition(v codec.PASTransition) (*PreparedPutPASTransition, error) {
	return putRow(cmdDomain, prefix.PASTransitionKey(prefix.Scope{}, v.Src, v.Dst), v, codec.EncodePASTransition)
}

type PreparedPutOrdinal = mutation[encodedRow[codec.Ordinal]]

func PreparePutOrdinal(v codec.Ordinal) (*PreparedPutOrdinal, error) {
	if v.Ordinal < 0 {
		return nil, fmt.Errorf("ordinal must be non-negative: %w", ErrInvalidRequest)
	}
	return putRow(cmdDomain, prefix.OrdinalKey(prefix.Scope{}, v.ParentID, v.ChildID), v, codec.EncodeOrdinal)
}

type PreparedPutEpisode = mutation[encodedRow[codec.Episode]]

func PreparePutEpisode(v codec.Episode) (*PreparedPutEpisode, error) {
	return putRow(cmdDomain, prefix.EpisodeKey(prefix.Scope{}, v.ID), v, codec.EncodeEpisode)
}

type PreparedPutCoherence = mutation[encodedRow[codec.Coherence]]

func PreparePutCoherence(v codec.Coherence) (*PreparedPutCoherence, error) {
	return putRow(cmdDomain, prefix.CoherenceKey(prefix.Scope{}), v, codec.EncodeCoherence)
}

type PreparedPutVaultWeights = mutation[encodedRow[codec.VaultWeights]]

func PreparePutVaultWeights(v codec.VaultWeights) (*PreparedPutVaultWeights, error) {
	return putRow(cmdDomain, prefix.VaultWeightsKey(prefix.Scope{}), v, codec.EncodeVaultWeights)
}

type PreparedPutDreamState = mutation[encodedRow[codec.DreamState]]

func PreparePutDreamState(v codec.DreamState) (*PreparedPutDreamState, error) {
	return putRow(cmdDomain, prefix.DreamStateKey(prefix.Scope{}), v, codec.EncodeDreamState)
}

type PreparedPutProspectiveIntent = mutation[encodedRow[codec.ProspectiveIntent]]

func PreparePutProspectiveIntent(v codec.ProspectiveIntent) (*PreparedPutProspectiveIntent, error) {
	return putRow(cmdDomain, prefix.ProspectiveIntentKey(prefix.Scope{}, v.Cue, v.ID), v, codec.EncodeProspectiveIntent)
}

func orderedPair(a, b [16]byte) ([16]byte, [16]byte) {
	if bytes.Compare(a[:], b[:]) > 0 {
		return b, a
	}
	return a, b
}

type contradictionPair struct{ a, b [16]byte }
type PreparedDeleteContradiction = mutation[contradictionPair]

func PrepareDeleteContradiction(a, b [16]byte) (*PreparedDeleteContradiction, error) {
	a, b = orderedPair(a, b)
	if a == b || a == [16]byte{} {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdDomain, contradictionPair{a, b}, 0, func(w *cmdScratch, s prefix.Scope, _ int64, p contradictionPair) (any, error) {
		w.Delete(prefix.ContradictionKey(s, p.a, p.b))
		return nil, nil
	}), nil
}

type PreparedPutEpisodeFrame = mutation[encodedRow[codec.EpisodeFrame]]

func PreparePutEpisodeFrame(f codec.EpisodeFrame) (*PreparedPutEpisodeFrame, error) {
	if f.Position >= math.MaxInt {
		return nil, ErrInvalidRequest
	}
	row, err := freezeRow(prefix.EpisodeFrameKey(prefix.Scope{}, f.EpisodeID, f.Position), f, codec.EncodeEpisodeFrame)
	if err != nil {
		return nil, err
	}
	return newMutation(cmdDomain, row, row.size(), func(w *cmdScratch, s prefix.Scope, _ int64, r encodedRow[codec.EpisodeFrame]) (any, error) {
		key := r.scopedKey(s)
		_, id, pos, err := prefix.ParseEpisodeFrameKey(key)
		if err != nil {
			return nil, err
		}
		epKey := prefix.EpisodeKey(s, id)
		ep, ok, err := scratchRow(w, epKey, codec.DecodeEpisode)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrNotFound
		}
		if ep.ClosedAt != nil {
			return nil, ErrConflict
		}
		if int(pos) >= ep.FrameCount {
			ep.FrameCount = int(pos) + 1
			raw, err := codec.EncodeEpisode(ep)
			if err != nil {
				return nil, err
			}
			w.Set(epKey, raw)
		}
		w.Set(key, r.value)
		return nil, nil
	}), nil
}

type episodeID [16]byte
type PreparedDeleteEpisode = mutation[episodeID]

func PrepareDeleteEpisode(id [16]byte) (*PreparedDeleteEpisode, error) {
	if id == [16]byte{} {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdDomain, episodeID(id), 0, func(w *cmdScratch, s prefix.Scope, _ int64, id episodeID) (any, error) {
		w.Delete(prefix.EpisodeKey(s, prefix.ID16(id)))
		deletePrefix(w, prefix.EpisodeFramePrefix(s, prefix.ID16(id)))
		return nil, nil
	}), nil
}

type intentKey struct {
	cue string
	id  [16]byte
}

type PreparedDeleteProspectiveIntent = mutation[intentKey]

func PrepareDeleteProspectiveIntent(cue string, id [16]byte) (*PreparedDeleteProspectiveIntent, error) {
	if cue == "" || id == [16]byte{} {
		return nil, ErrInvalidRequest
	}
	if len(prefix.ProspectiveIntentKey(prefix.Scope{}, cue, id)) > codec.MaxSingleRowBytes {
		return nil, ErrTooLarge
	}
	return newMutation(cmdDomain, intentKey{strings.Clone(cue), id}, len(cue), func(w *cmdScratch, s prefix.Scope, _ int64, k intentKey) (any, error) {
		w.Delete(prefix.ProspectiveIntentKey(s, k.cue, k.id))
		return nil, nil
	}), nil
}

type RecallEventInput struct {
	Event          *codec.RecallEvent
	ReadOnlyHeader *codec.RecallReadOnlyHeader
	Label          *codec.RecallLabel
	DayMarker      *codec.RecallDayMarker
}

type PreparedPutRecallEvent = mutation[[]KV]

func PreparePutRecallEvent(in RecallEventInput) (*PreparedPutRecallEvent, error) {
	var rows []KV
	var size int
	var event [16]byte
	s := prefix.Scope{}
	if e := in.Event; e != nil {
		row, err := freezeRow(prefix.RecallEventKey(s, e.ID), *e, codec.EncodeRecallEvent)
		if err != nil {
			return nil, err
		}
		rows = append(rows, KV{row.key, row.value})
		event = e.ID
	}
	if h := in.ReadOnlyHeader; h != nil {
		if event != [16]byte{} && event != h.EventID {
			return nil, ErrInvalidRequest
		}
		row, err := freezeRow(prefix.RecallReadOnlyHeaderKey(s, h.EventID), *h, codec.EncodeRecallReadOnlyHeader)
		if err != nil {
			return nil, err
		}
		rows = append(rows, KV{row.key, row.value})
		event = h.EventID
	}
	if l := in.Label; l != nil {
		if event != [16]byte{} && event != l.EventID {
			return nil, ErrInvalidRequest
		}
		row, err := freezeRow(prefix.RecallLabelKey(s, l.EventID, l.EngramID, l.CredHash), *l, codec.EncodeRecallLabel)
		if err != nil {
			return nil, err
		}
		rows = append(rows, KV{row.key, row.value})
	}
	if d := in.DayMarker; d != nil {
		if l := in.Label; l != nil && (l.EngramID != d.EngramID || l.CredHash != d.CredHash) {
			return nil, ErrInvalidRequest
		}
		row, err := freezeRow(prefix.RecallDayMarkerKey(s, d.DayID, d.EngramID, d.CredHash), *d, codec.EncodeRecallDayMarker)
		if err != nil {
			return nil, err
		}
		rows = append(rows, KV{row.key, row.value})
	}
	if len(rows) == 0 {
		return nil, ErrInvalidRequest
	}
	for _, r := range rows {
		size += len(r.Key) + len(r.Value) + 48
	}
	return newMutation(cmdDomain, rows, size, func(w *cmdScratch, s prefix.Scope, _ int64, rows []KV) (any, error) {
		for _, r := range rows {
			key := cloneBytesExact(r.Key)
			scope := prefix.EncodeScope(s)
			copy(key[1:], scope[:])
			w.Set(key, r.Value)
		}
		return nil, nil
	}), nil
}

type PreparedPutWorkJob = mutation[encodedRow[codec.WorkJob]]
type workKey struct {
	id    [16]byte
	stage byte
	space [32]byte
	rev   uint64
}

type PreparedDeleteWorkJob = mutation[workKey]

func workDueKey(s prefix.Scope, j codec.WorkJob) []byte {
	return prefix.WorkDueIdxKey(s, j.DueAtNs, j.Stage, j.SpaceID, j.EngramID, j.InputRev)
}

func removeDue(w *cmdScratch, s prefix.Scope, key []byte) error {
	old, ok, err := scratchRow(w, key, codec.DecodeWorkJob)
	if err != nil {
		return err
	}
	if ok {
		w.Delete(workDueKey(s, old))
	}
	return nil
}

func PreparePutWorkJob(j codec.WorkJob) (*PreparedPutWorkJob, error) {
	if j.EngramID == [16]byte{} || j.InputRev == 0 {
		return nil, ErrInvalidRequest
	}
	row, err := freezeRow(prefix.WorkJobKey(prefix.Scope{}, j.EngramID, j.Stage, j.SpaceID, j.InputRev), j, codec.EncodeWorkJob)
	if err != nil {
		return nil, err
	}
	return newMutation(cmdDomain, row, row.size(), func(w *cmdScratch, s prefix.Scope, _ int64, r encodedRow[codec.WorkJob]) (any, error) {
		key := r.scopedKey(s)
		j, err := codec.DecodeWorkJob(r.value)
		if err != nil {
			return nil, err
		}
		h, ok, err := readHeaderScratch(w, s, j.EngramID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrNotFound
		}
		if h.InputRev != j.InputRev || h.State.IsRetired() {
			return nil, ErrConflict
		}
		if err := removeDue(w, s, key); err != nil {
			return nil, err
		}
		w.Set(key, r.value)
		w.Set(workDueKey(s, j), codec.EncodeMarker())
		return nil, nil
	}), nil
}

func PrepareDeleteWorkJob(j codec.WorkJob) (*PreparedDeleteWorkJob, error) {
	if j.EngramID == [16]byte{} || j.InputRev == 0 {
		return nil, ErrInvalidRequest
	}
	return newMutation(cmdDomain, workKey{j.EngramID, j.Stage, j.SpaceID, j.InputRev}, 0, func(w *cmdScratch, s prefix.Scope, _ int64, k workKey) (any, error) {
		key := prefix.WorkJobKey(s, k.id, k.stage, k.space, k.rev)
		if err := removeDue(w, s, key); err != nil {
			return nil, err
		}
		w.Delete(key)
		return nil, nil
	}), nil
}
