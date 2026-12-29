package upgrade

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/cockroachdb/pebble"
	v1 "github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
	"github.com/vmihailenco/msgpack/v5"
)

func (t *productionTarget) edge(v *importVault, r Record, out rowSink) error {
	f := r.Fields
	src, dst := memoryID(f[0]), memoryID(f[1])
	var weight float32
	archive := r.Family == "ArchiveAssoc"
	if archive {
		f = f[2:]
	} else {
		weight = keys.WeightFromComplement([4]byte(f[2]))
		f = f[3:]
	}
	rel := binary.BigEndian.Uint16(f[0])
	edge := codec.AssocEdge{RelType: codec.RelType(rel), Weight: weight, Confidence: float32BE(f[1]), CreatedAtNs: int64(binary.BigEndian.Uint64(f[2])), LastActivatedAtNs: int64(int32(binary.BigEndian.Uint32(f[3]))) * int64(time.Second)}
	if edge.CreatedAtNs != 0 {
		edge.TimePresenceMask |= codec.AssocTimeCreated
	}
	if edge.LastActivatedAtNs != 0 {
		edge.TimePresenceMask |= codec.AssocTimeLastActivated
	}
	if len(f) > 4 {
		edge.PeakWeight = float32BE(f[4])
	}
	if len(f) > 5 {
		edge.CoActivationCount = binary.BigEndian.Uint32(f[5])
	}
	if len(f) > 6 {
		edge.RestoredAtNs = int64(int32(binary.BigEndian.Uint32(f[6]))) * int64(time.Second)
		if edge.RestoredAtNs != 0 {
			edge.TimePresenceMask |= codec.AssocTimeRestored
		}
	}
	return t.writeEdge(r, v, src, dst, edge, archive, out)
}

func (t *productionTarget) writeEdge(r Record, v *importVault, src, dst memoryID, edge codec.AssocEdge, archive bool, out rowSink) error {
	rel := uint16(edge.RelType)
	key := prefix.AssocEdgeKey(v.scope, src, rel, dst)
	if archive {
		edge.Weight = edge.PeakWeight
		key = prefix.ArchiveAssocKey(v.scope, src, rel, dst)
	}
	if edge.RelType != codec.RelSupersedes {
		return t.uniqueRows(r, out).at(key)(codec.EncodeAssocEdge(edge))
	}
	declKey := prefix.SupersedeDeclKey(v.scope, dst, src)
	first, err := t.claim(declKey)
	if err != nil {
		return err
	}
	if !first {
		return t.seal(r, out)
	}
	n := v.graph[dst]
	if n == nil || v.graph[src] == nil {
		return t.seal(r, out)
	}
	decl := codec.SupersedeDecl{PredID: dst, SuccID: src, LineageID: n.member.LineageID, Kind: codec.SupersedeKindLink, DeclaredAtNs: edge.CreatedAtNs}
	if err := out.at(declKey)(codec.EncodeSupersedeDecl(decl)); err != nil {
		return err
	}
	return out.at(key)(codec.EncodeAssocEdge(edge))
}

func (t *productionTarget) digest(v *importVault, r Record, out rowSink) error {
	id := memoryID(r.Fields[0])
	raw := r.SourceValue
	if r.Family == "DigestFailure" {
		stage := binary.BigEndian.Uint16(r.Fields[1])
		if stage > 255 || stage == 0 {
			return t.seal(r, out)
		}
		state := codec.DigestState{Stage: byte(stage), InputRev: 1, Status: codec.DigestStatusFailed, Detail: hex.EncodeToString(raw)}
		return t.uniqueRows(r, out).at(prefix.DigestStateKey(v.scope, id, state.Stage, [32]byte(raw)))(codec.EncodeDigestState(state))
	}
	const (
		embedFailed  = 0x80
		enrichFailed = 0x100
		enrichStage  = 0x04
	)
	flags := uint16(raw[0])
	if len(raw) == 1 && flags&embedFailed != 0 {
		flags |= enrichFailed
	}
	if len(raw) > 1 {
		flags = binary.LittleEndian.Uint16(raw)
	}
	if r.Family == "DigestFlags" {
		_, err := get(t.source, keys.EnrichmentStageRevKey([8]byte(r.Vault), id))
		if err == nil {
			flags &= 0x83
			raw = raw[:min(2, len(raw))]
		} else if !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
	}
	for i := range 8 {
		stage := byte(1 << i)
		state := codec.DigestState{Stage: stage, InputRev: 1}
		switch {
		case stage == embedFailed && flags&embedFailed != 0:
			state.Status = codec.DigestStatusFailed
		case stage == enrichStage && flags&enrichFailed != 0:
			state.Status = codec.DigestStatusFailed
			state.Detail = "0x100"
		case flags&uint16(stage) != 0:
			state.Status = codec.DigestStatusApplied
			state.StageRev = 1
		}
		if len(raw) == 34 && i >= 3 && i <= 6 {
			state.StageRev = max(state.StageRev, binary.BigEndian.Uint64(raw[2+(i-3)*8:]))
		}
		if state.StageRev == 0 && state.Status != codec.DigestStatusFailed {
			continue
		}
		if err := t.uniqueRows(r, out).at(prefix.DigestStateKey(v.scope, id, stage, [32]byte{}))(codec.EncodeDigestState(state)); err != nil {
			return err
		}
	}
	if flags > 255 || flags == 0 {
		return t.seal(r, out)
	}
	return nil
}

func (t *productionTarget) entity(r Record, s prefix.Scope, out rowSink) error {
	f := r.Fields
	switch r.Family {
	case "Entity":
		var e struct {
			Name       string  `msgpack:"name" json:"name"`
			Type       string  `msgpack:"type" json:"type"`
			Confidence float32 `msgpack:"confidence" json:"confidence"`
			First      int64   `msgpack:"first_seen" json:"first_seen"`
			Last       int64   `msgpack:"updated_at" json:"updated_at"`
			Count      int32   `msgpack:"mention_count" json:"mention_count"`
			Source     string  `msgpack:"source" json:"source"`
			State      string  `msgpack:"state" json:"state"`
			MergedInto string  `msgpack:"merged_into" json:"merged_into"`
		}
		var err error
		var extra bool
		if json.Valid(f[1]) {
			d := json.NewDecoder(bytes.NewReader(f[1]))
			d.DisallowUnknownFields()
			if d.Decode(&e) != nil {
				extra = true
				err = json.Unmarshal(f[1], &e)
			}
		} else {
			d := msgpack.NewDecoder(bytes.NewReader(f[1]))
			d.DisallowUnknownFields(true)
			if d.Decode(&e) != nil {
				extra = true
				err = msgpack.Unmarshal(f[1], &e)
			}
		}
		rec := codec.EntityRecord{Name: strings.ToLower(strings.TrimSpace(e.Name)), Source: e.Source, State: e.State, MergedInto: e.MergedInto, EntityType: e.Type, Confidence: e.Confidence, FirstSeenNs: e.First, LastSeenNs: e.Last, MentionCount: uint64(max(e.Count, 0))}
		if err != nil || rec.Name == "" {
			return t.seal(r, out)
		}
		if rec.Name != e.Name {
			rec.DisplayName = e.Name
		}
		if rec.Source == "inline" {
			rec.Source = ""
		}
		if rec.State == "active" {
			rec.State = ""
		}
		if extra || e.Count < 0 || (e.Source != "" && e.Source != "inline") || (e.State != "" && e.State != "active") || e.MergedInto != "" {
			if err := t.seal(r, out); err != nil {
				return err
			}
		}
		return t.uniqueRows(r, out).at(prefix.EntityKey(s, rec.Name))(codec.EncodeEntityRecord(rec))
	case "EntityEngramLink":
		exists, err := t.hasMemory([8]byte(r.Vault), memoryID(f[0]))
		if err != nil {
			return err
		}
		if !exists {
			return t.seal(r, out)
		}
		key := keys.EntityKey([8]byte(r.Vault), [8]byte(f[1]))
		raw, err := get(t.source, key)
		if errors.Is(err, pebble.ErrNotFound) {
			raw, err = get(t.source, append([]byte{v1.Entity}, f[1]...))
		}
		if err != nil && !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
		e, ok := parseEntity(append([]byte{v1.Entity}, f[1]...), raw)
		name := strings.ToLower(strings.TrimSpace(e.Name))
		if !ok || name == "" {
			return t.seal(r, out)
		}
		return out(prefix.EntityMentionKey(s, memoryID(f[0]), name), codec.EncodeMarker())
	case "Relationship":
		var rel struct {
			Weight  float32 `msgpack:"weight"`
			Updated int64   `msgpack:"updated_at"`
			Source  string  `msgpack:"source"`
		}
		if err := msgpack.Unmarshal(f[4], &rel); err != nil {
			return err
		}
		if rel.Source != "" {
			if err := t.seal(r, out); err != nil {
				return err
			}
		}
		rec := codec.RelationshipRecord{Source: rel.Source, From: string(f[1]), Predicate: string(f[2]), To: string(f[3]), Confidence: rel.Weight, CreatedAtNs: rel.Updated}
		return t.uniqueRows(r, out).at(prefix.RelationshipKey(s, memoryID(f[0]), rec.From, rec.Predicate, rec.To))(codec.EncodeRelationshipRecord(rec))
	case "CoOccurrence":
		a, b := string(f[0]), string(f[1])
		if b < a {
			a, b = b, a
		}
		return t.uniqueRows(r, out).at(prefix.CoOccurrenceKey(s, a, b))(codec.EncodeCoOccurrence(codec.CoOccurrence{Count: uint64(binary.BigEndian.Uint32(f[2]))}))
	case "ProspectiveIntent":
		var intent struct {
			Cues []string `msgpack:"q"`
		}
		if msgpack.Unmarshal(f[2], &intent) == nil {
			for _, cue := range intent.Cues {
				if keys.EntityNameHash(cue) == [8]byte(f[0]) {
					k := prefix.EncodeEscapedString(scoped(s, prefix.VaultPrivateState, prefix.KindPrivProspectiveIntent), cue)
					return out.fields(append(k, f[1]...), f[2])
				}
			}
		}
	}
	return t.seal(r, out)
}
