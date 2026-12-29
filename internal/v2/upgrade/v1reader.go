package upgrade

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/prefix"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/storage/keys"
	"github.com/scrypster/muninndb/internal/storage/migrate"
	"github.com/scrypster/muninndb/internal/types"
	"github.com/scrypster/muninndb/internal/v2/spaces"
	"github.com/vmihailenco/msgpack/v5"
)

type Disposition string

const (
	Convert             Disposition = "convert"
	Rebuild             Disposition = "rebuild"
	UnresolvedLegacyRow Disposition = "unresolved"
)

type Tuple struct {
	Family string
	Vault  []byte
	Fields [][]byte
}

type Record struct {
	Tuple
	Disposition            Disposition
	SourceKey, SourceValue []byte
}

var legacyMetadata = map[string]string{
	"\x19\xff\xff\xff\xff\xff\xff\xff\xff": "seq_counter",
	"\x19\x02last_app":                     "last_applied",
	"\x19\x03schema_v":                     "schema_version",
	"\x19\x03cluster_epoch":                "cluster_epoch",
	"\x19\x03node_role":                    "node_role",
	"\x19\x10snap_complete":                "snap_complete",
}

func metadata(k []byte) string {
	if bytes.HasPrefix(k, []byte{prefix.Replication, 2}) {
		return string(k[2:])
	}
	return legacyMetadata[string(k)]
}

func sourceVersion(db pebble.Reader) (Version, uint64, error) {
	var version Version
	var head uint64
	seen := map[string]uint64{}
	read := func(k []byte, name string) error {
		b, err := get(db, k)
		if errors.Is(err, pebble.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(b) != 8 && !(name == "last_applied" && len(b) == 12) {
			return fmt.Errorf("invalid %s or incomplete snapshot", name)
		}
		n := binary.BigEndian.Uint64(b[:8])
		if old, ok := seen[name]; ok && old != n {
			return fmt.Errorf("conflicting replication %s", name)
		}
		seen[name] = n
		switch name {
		case "mig_ver":
			version.Migration = n
		case "schema_version":
			version.Schema = n
		case "seq_counter", "last_applied":
			head = max(head, n)
		}
		return nil
	}
	if err := read([]byte("\xffmig_ver"), "mig_ver"); err != nil {
		return version, 0, err
	}
	for k, name := range legacyMetadata {
		if name == "node_role" || name == "cluster_epoch" {
			continue
		}
		if err := read(append([]byte{prefix.Replication, 2}, name...), name); err != nil {
			return version, 0, err
		}
		if version.Migration < 5 {
			if err := read([]byte(k), name); err != nil {
				return version, 0, err
			}
		}
	}
	if version.Schema > 2 || version.Migration > 7 {
		return version, 0, fmt.Errorf("unsupported v1 schema %d migration %d", version.Schema, version.Migration)
	}
	return version, head, nil
}

func sourceDigest(db pebble.Reader) ([32]byte, uint64, error) {
	var size uint64
	h := sha256.New()
	err := scan(db, nil, nil, func(k, v []byte) error {
		size += uint64(len(k) + len(v))
		frame(h, k)
		frame(h, v)
		return nil
	})
	return [32]byte(h.Sum(nil)), size, err
}

type decoder struct {
	version Version
	scratch *pebble.DB
	source  pebble.Reader
}

func (d decoder) own(kind byte, id, vault []byte) error {
	k := append([]byte{0x4b, kind}, id...)
	owner, err := get(d.scratch, k)
	if errors.Is(err, pebble.ErrNotFound) {
		return d.scratch.Set(k, vault, pebble.NoSync)
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(owner, vault) {
		return d.scratch.Set(k, nil, pebble.NoSync)
	}
	return nil
}

func (d decoder) indexOwners() error {
	for _, p := range []byte{prefix.Engram, prefix.VaultMeta, prefix.EntityReverseIndex, prefix.RelEntityIndex, prefix.ProspectiveIntent, prefix.EntityEngramLink, prefix.Relationship} {
		if p > prefix.VaultMeta && d.version.Migration >= 6 {
			continue
		}
		err := scan(d.source, []byte{p}, []byte{p + 1}, func(k, v []byte) error {
			switch {
			case p == prefix.Engram && len(k) == 25:
				return d.own(p, k[9:], k[1:9])
			case p == prefix.VaultMeta && len(k) == 9:
				return d.own(p, v, k[1:9])
			case p == prefix.EntityReverseIndex && len(k) == 33:
				return d.referenceEntity(k[1:9], k[9:17], 1)
			case p == prefix.EntityEngramLink && len(k) == 33:
				return d.referenceEntity(k[25:], k[1:9], 0)
			case p == prefix.Relationship:
				a, b, ok := keys.RelationshipEndpoints(k)
				if ok {
					if err := d.referenceEntity(a[:], k[1:9], 0); err != nil {
						return err
					}
					return d.referenceEntity(b[:], k[1:9], 0)
				}
			case len(k) == 33 && (p == prefix.RelEntityIndex || p == prefix.ProspectiveIntent):
				return d.referenceEntity(k[9:17], k[1:9], 0)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (d decoder) owner(kind byte, id []byte) ([]byte, error) {
	b, err := get(d.scratch, append([]byte{0x4b, kind}, id...))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	}
	if err == nil && len(b) != 8 {
		return nil, fmt.Errorf("ambiguous legacy owner for family %x", kind)
	}
	return b, err
}

func (d decoder) read(visit func(Record) error) error {
	if d.source == nil {
		return nil
	}
	return scan(d.source, nil, nil, func(k, v []byte) error {
		r := Record{SourceKey: bytes.Clone(k), SourceValue: bytes.Clone(v), Disposition: Convert}
		if d.version.Migration < 6 && len(k) == 9 && k[0] == prefix.Entity {
			return d.readLegacyEntity(r, visit)
		}
		if err := d.decode(&r); err != nil {
			return fmt.Errorf("decode legacy family %x: %w", k[:min(len(k), 1)], err)
		}
		return visit(r)
	})
}

func (r *Record) unresolved() error {
	r.Disposition = UnresolvedLegacyRow
	r.Tuple = Tuple{"UnresolvedLegacyRow", nil, [][]byte{r.SourceKey, r.SourceValue}}
	return nil
}

func (d decoder) decode(r *Record) error {
	k, v := r.SourceKey, r.SourceValue
	if len(k) == 0 {
		return r.unresolved()
	}
	p := k[0]
	if p == 0xff {
		switch string(k[1:]) {
		case "mig_ver", "last_mol_seq", "vcount_clean":
			r.Family = "LegacyMetadata"
			r.Fields = [][]byte{k[1:], v}
			return nil
		}
		return r.unresolved()
	}
	if p == prefix.Replication || p == prefix.Idempotency {
		if name := metadata(k); name != "" && (p == prefix.Replication || d.version.Migration < 5) {
			r.Family = "ReplicationMetadata"
			switch name {
			case "repl_halt":
				r.Family = "ReplicationHalt"
			case "seq_counter", "last_applied", "schema_version", "snap_complete", "node_role", "cluster_epoch":
			default:
				return r.unresolved()
			}
			r.Fields = [][]byte{[]byte(name), v}
			return nil
		}
		currentLog := p == prefix.Replication && len(k) == 10 && k[1] == 1
		oldLog := d.version.Migration < 5 && migrate.IsLegacyReplicationLogEntry(k, v)
		if currentLog || oldLog {
			r.Family = "ReplicationLog"
			r.Fields = [][]byte{k[len(k)-8:], v}
			return nil
		}
		var receipt struct {
			ID      string `json:"engram_id"`
			Created int64  `json:"created_at"`
		}
		if p != prefix.Idempotency || len(k) != 9 || json.Unmarshal(v, &receipt) != nil {
			return r.unresolved()
		}
		id, err := types.ParseULID(receipt.ID)
		if err != nil {
			return r.unresolved()
		}
		r.Vault, err = d.owner(prefix.Engram, id[:])
		if err != nil {
			return err
		}
		if r.Vault == nil {
			return r.unresolved()
		}
		r.Family = "LegacyReceipt"
		r.Fields = [][]byte{k[1:], id[:], binary.BigEndian.AppendUint64(nil, uint64(receipt.Created))}
		return nil
	}
	if d.version.Migration < 3 {
		switch p {
		case prefix.DigestFlags:
			if len(k) != 17 || len(v) != 1 {
				p = prefix.AdminUser
			}
		case prefix.Coherence:
			if len(k) != 9 {
				p = prefix.APIKey
			}
		case prefix.VaultWeights:
			if len(k) != 9 {
				p = prefix.APIKeyVaultIdx
			}
		case prefix.AssocWeightIndex:
			if len(k) != 41 || len(v) != 4 {
				p = prefix.VaultConfig
			}
		}
	}
	if p >= prefix.Capability && p <= prefix.VaultConfig {
		return d.credential(r, p)
	}
	if p == prefix.ProviderHealth {
		if len(k) != 33 || !json.Valid(v) {
			return r.unresolved()
		}
		r.Family = "ProviderHealth"
		r.Fields = [][]byte{k[1:], v}
		return nil
	}
	if p == prefix.DigestFlags {
		if len(k) != 17 || (len(v) != 1 && len(v) != 2 && len(v) != 34) {
			return r.unresolved()
		}
		owner, err := d.owner(prefix.Engram, k[1:])
		if err != nil {
			return err
		}
		if owner == nil {
			return r.unresolved()
		}
		r.Vault = owner
		r.Fields = [][]byte{k[1:], v}
		r.Family = "DigestFlags"
		return nil
	}
	if len(k) < 9 {
		return r.unresolved()
	}
	for _, e := range prefix.All() {
		if e.Byte == p {
			r.Family = e.Name
			break
		}
	}
	if r.Family == "" {
		return r.unresolved()
	}
	r.Vault = k[1:9]
	r.Fields = [][]byte{k[9:], v}
	switch p {
	case prefix.EnrichmentStageRev:
		if len(k) != 25 || len(v) != 34 {
			return r.unresolved()
		}
	case prefix.DigestFailure:
		if len(k) != 27 || len(v) != 32 {
			return r.unresolved()
		}
		r.Fields = [][]byte{k[9:25], k[25:], v}
	case prefix.VaultMeta:
		if len(k) == 10 && k[9] == 1 {
			r.Family = "LegacyMetadata"
			return nil
		}
		if len(k) != 9 || len(v) == 0 {
			return errors.New("invalid vault registration")
		}
		_, err := d.owner(p, v)
		return err
	case prefix.VaultNameIndex:
		if len(k) != 9 || len(v) != 8 {
			return errors.New("invalid vault index")
		}
		r.Vault = v
		r.Fields = [][]byte{k[1:]}
		r.Disposition = Rebuild
	case prefix.Engram:
		if len(k) != 25 {
			return errors.New("invalid engram key")
		}
		e, err := erf.DecodeAt([16]byte(k[9:]), v)
		if err != nil {
			return err
		}
		data, err := msgpack.Marshal(e)
		if err != nil {
			return err
		}
		r.Fields = [][]byte{k[9:], data}
		if len(e.Embedding) > 0 {
			start := binary.BigEndian.Uint32(v[erf.OffsetEmbedOff:])
			n := binary.BigEndian.Uint32(v[erf.OffsetEmbedLen:])
			r.Fields = append(r.Fields, []byte{v[5] & erf.FlagEmbedQuantized}, v[start:start+n])
		}
	case prefix.Embedding:
		if len(k) != 25 || len(v) <= 8 || len(v)-8 > math.MaxUint16 {
			return r.unresolved()
		}
		r.Family = "AffineVector"
		r.Fields = [][]byte{k[9:], v[:8], v[8:]}
	case prefix.HNSWNode:
		if len(k) != 26 {
			return r.unresolved()
		}
		if k[25] != 0xff {
			r.Disposition = Rebuild
			break
		}
		if len(v) == 0 || len(v)%4 != 0 || len(v)/4 > math.MaxUint16 {
			return r.unresolved()
		}
		r.Family = "FloatVector"
		r.Fields = [][]byte{k[9:25], v}
	case prefix.EntityReverseIndex:
		if len(k) != 33 {
			return r.unresolved()
		}
		r.Vault = k[9:17]
		r.Fields = [][]byte{k[1:9], k[17:], v}
		r.Disposition = Rebuild
	case prefix.CoOccurrence:
		var pair struct {
			A     string  `msgpack:"a"`
			B     string  `msgpack:"b"`
			Count *uint32 `msgpack:"n"`
		}
		if len(k) != 25 || msgpack.Unmarshal(v, &pair) != nil || pair.Count == nil || keys.EntityNameHash(pair.A) != [8]byte(k[9:17]) || keys.EntityNameHash(pair.B) != [8]byte(k[17:]) {
			return r.unresolved()
		}
		r.Fields = [][]byte{[]byte(pair.A), []byte(pair.B), binary.BigEndian.AppendUint32(nil, *pair.Count)}
	case prefix.Relationship:
		return relationship(r)
	case prefix.ContentHash, prefix.UpsertKey:
		if len(k) != 41 || len(v) != 16 {
			return errors.New("invalid ownership record")
		}
	case prefix.Contradiction:
		if len(k) != 31 || (len(v) != 16 && len(v) != 24) {
			return r.unresolved()
		}
		var detectedAt []byte
		if len(v) == 24 {
			detectedAt = v[16:]
		}
		r.Fields = [][]byte{k[15:], v[:16], detectedAt, k[9:13], k[13:15]}
	case prefix.StateIndex:
		if len(k) != 26 {
			return r.unresolved()
		}
		r.Fields = [][]byte{k[10:], k[9:10], v}
		r.Disposition = Rebuild
	case prefix.Provenance:
		if len(k) != 37 || !json.Valid(v) {
			return r.unresolved()
		}
		r.Fields = [][]byte{k[9:25], k[25:33], k[33:], v}
	case prefix.Episode:
		if len(k) == 30 && k[25] == 0xff {
			r.Family = "EpisodeFrame"
			r.Fields = [][]byte{k[9:25], k[26:], v}
		} else if len(k) != 25 {
			return r.unresolved()
		}
	case prefix.RecallEvent:
		return recallRecord(r)
	case prefix.ArchiveAssoc, prefix.AssocFwd, prefix.AssocRev:
		if p == prefix.AssocRev {
			r.Disposition = Rebuild
		}
		return association(r)
	case prefix.Ordinal, prefix.Transition:
		if len(k) != 41 || len(v) != 4 {
			return r.unresolved()
		}
		r.Fields = [][]byte{k[9:25], k[25:], v}
	case prefix.Entity:
		if len(k) != 17 || !migrate.IsLegacyEntityRecord(append([]byte{prefix.Entity}, k[9:]...), v) {
			return r.unresolved()
		}
	case prefix.EntityEngramLink:
		if len(k) != 33 {
			return r.unresolved()
		}
		r.Fields = [][]byte{k[9:25], k[25:], v}
	case prefix.Lease:
		if len(k) != 25 || !json.Valid(v) {
			return r.unresolved()
		}
	case prefix.ProspectiveIntent:
		if len(k) != 33 {
			return r.unresolved()
		}
		r.Fields = [][]byte{k[9:17], k[17:], v}
	case prefix.EmbedModel:
		return embeddingRecord(r)
	case prefix.Coherence, prefix.VaultWeights, prefix.DreamState:
		if len(k) != 9 {
			return r.unresolved()
		}
		r.Fields = [][]byte{v}
	case prefix.Meta, prefix.FTSPosting, prefix.Trigram, prefix.FTSStats, prefix.TermStats,
		prefix.TagIndex, prefix.CreatorIndex, prefix.RelevanceBucket, prefix.AssocWeightIndex,
		prefix.VaultCount, prefix.BucketMigration, prefix.FTSVersion, prefix.LastAccess,
		prefix.RelEntityIndex, prefix.EvolveRepairMark, prefix.RawTagRange,
		prefix.AssocWeightRepairMark, prefix.SupersedesRestoreMark:
		r.Disposition = Rebuild
	default:
		return r.unresolved()
	}
	return nil
}

func embeddingRecord(r *Record) error {
	k, v := r.SourceKey, r.SourceValue
	switch {
	case len(k) == 9:
		r.Fields = [][]byte{v}
	case len(k) == 10 && k[9] == 's':
		r.Family = "SpaceManifest"
		_, err := decodeSpaceManifest(v)
		return err
	case len(k) == 26 && k[9] == 'a':
		if !bytes.Equal(v, []byte{1}) {
			return r.unresolved()
		}
		r.Family = "CallerEmbedding"
		r.Fields = [][]byte{k[10:]}
	case len(k) == 42 && k[9] == 'c':
		r.Family = "CalibrationSnapshot"
		r.Fields = [][]byte{k[10:], v}
	case len(k) == 68 && k[9] == 'v':
		id, err := parseSpaceULID(string(k[42:]))
		if err != nil {
			return r.unresolved()
		}
		r.Family = "SpaceVector"
		r.Fields = [][]byte{k[10:42], id[:], v}
	default:
		return r.unresolved()
	}
	return nil
}

func decodeSpaceManifest(raw []byte) (*storage.SpaceManifest, error) {
	var m storage.SpaceManifest
	if err := decodeSpaceRow(raw, &m); err != nil {
		return nil, fmt.Errorf("invalid embedding space manifest: %w", err)
	}
	s := m.State
	if s.Epoch == 0 || s.Desired.ID == (spaces.SpaceID{}) || m.Completed < 0 || m.Completed > m.Total {
		return nil, errors.New("invalid embedding space state")
	}
	for _, space := range []spaces.Space{s.Active, s.Desired, s.Previous} {
		if space != (spaces.Space{}) && (space.Dim == 0 || m.Specs[space.ID].Dim != space.Dim) {
			return nil, errors.New("invalid embedding space reference")
		}
	}
	for id, spec := range m.Specs {
		if actual, err := spec.ID(); err != nil || actual != id || m.Configured[id] == (spaces.SpaceID{}) {
			return nil, errors.New("invalid embedding space identity")
		}
	}
	for id, until := range m.Frozen {
		_, known := m.Specs[id]
		legacy := id == (spaces.SpaceID{}) && m.Legacy
		if (!known && !legacy) || until.IsZero() || id == s.Active.ID || id == s.Desired.ID {
			return nil, errors.New("invalid frozen embedding space")
		}
	}
	if s.Previous != (spaces.Space{}) && m.Frozen[s.Previous.ID].IsZero() {
		return nil, errors.New("missing embedding space rollback deadline")
	}
	if s.Cursor != "" {
		id, err := parseSpaceULID(s.Cursor)
		if err != nil {
			return nil, err
		}
		m.State.Cursor = hex.EncodeToString(id[:])
	}
	return &m, nil
}

func parseSpaceULID(s string) (types.ULID, error) {
	id, err := types.ParseULID(s)
	if err != nil || id.String() != s || id == (types.ULID{}) {
		return types.ULID{}, errors.New("invalid embedding space ULID")
	}
	return id, nil
}

func recallRecord(r *Record) error {
	k, v := r.SourceKey, r.SourceValue
	switch {
	case len(k) == keys.RecallEventKeyLen:
	case len(k) == keys.RecallROHeaderKeyLen && k[25] == keys.RecallChildROHeader:
		r.Family = "RecallReadOnlyHeader"
		r.Fields = [][]byte{k[9:25], v}
	case len(k) == keys.RecallLabelKeyLen && (k[25] == keys.RecallChildLabel || k[25] == keys.RecallChildDayMarker):
		r.Family = "RecallLabel"
		if k[25] == keys.RecallChildDayMarker {
			r.Family = "RecallDayMarker"
		}
		r.Fields = [][]byte{k[9:25], k[26:42], k[42:], v}
	default:
		return r.unresolved()
	}
	return nil
}

func association(r *Record) error {
	k, v := r.SourceKey, r.SourceValue
	if k[0] == prefix.ArchiveAssoc {
		if len(k) != 41 {
			return r.unresolved()
		}
		r.Fields = [][]byte{k[9:25], k[25:]}
	} else {
		if len(k) != 45 {
			return r.unresolved()
		}
		r.Fields = [][]byte{k[9:25], k[29:], k[25:29]}
	}
	if len(v) == 0 || len(v) == 18 && bytes.Equal(v, make([]byte, 18)) {
		v = make([]byte, 18)
		binary.BigEndian.PutUint32(v[2:], math.Float32bits(1))
	}
	switch len(v) {
	case 18, 22, 26, 30:
	default:
		return r.unresolved()
	}
	r.Fields = append(r.Fields, v[:2], v[2:6], v[6:14], v[14:18])
	for start := 18; start < len(v); start += 4 {
		r.Fields = append(r.Fields, v[start:start+4])
	}
	return nil
}

func relationship(r *Record) error {
	k, v := r.SourceKey, r.SourceValue
	var rel struct {
		From      string  `msgpack:"from_entity"`
		To        string  `msgpack:"to_entity"`
		Predicate *string `msgpack:"rel_type"`
	}
	a, b, ok := keys.RelationshipEndpoints(k)
	if !ok || msgpack.Unmarshal(v, &rel) != nil || rel.Predicate == nil || a != keys.EntityNameHash(rel.From) || b != keys.EntityNameHash(rel.To) {
		return r.unresolved()
	}
	if keys.IsLegacyRelationshipKey(k) {
		codes := []string{"", "manages", "uses", "depends_on", "implements", "created_by", "part_of", "causes", "contradicts", "supports", "co_occurs_with", "caches_with"}
		if k[33] != 0xff && (int(k[33]) >= len(codes) || k[33] == 0 || codes[k[33]] != *rel.Predicate) {
			return r.unresolved()
		}
	} else if keys.PredicateHash(*rel.Predicate) != [8]byte(k[33:41]) {
		return r.unresolved()
	}
	r.Fields = [][]byte{k[9:25], []byte(rel.From), []byte(*rel.Predicate), []byte(rel.To), v}
	return nil
}

func (d decoder) credential(r *Record, p byte) error {
	k, v := r.SourceKey, r.SourceValue
	invalid := errors.New("ambiguous legacy credential or vault configuration")
	if p != k[0] {
		_, err := get(d.source, append([]byte{p}, k[1:]...))
		if err == nil {
			return invalid
		}
		if !errors.Is(err, pebble.ErrNotFound) {
			return err
		}
	}
	var vault string
	r.Fields = [][]byte{k[1:], v}
	switch p {
	case prefix.AdminUser:
		var admin auth.AdminUser
		if json.Unmarshal(v, &admin) != nil || admin.Username == "" || admin.Username != string(k[1:]) || len(admin.PassHash) == 0 {
			return invalid
		}
		r.Family = "AdminUser"
		return nil
	case prefix.VaultConfig:
		var cfg auth.VaultConfig
		if json.Unmarshal(v, &cfg) != nil || cfg.Name != string(k[1:]) {
			return invalid
		}
		vault = cfg.Name
		r.Family = "VaultConfig"
	case prefix.APIKey, prefix.Capability:
		var key auth.APIKey
		if len(k) != 17 || json.Unmarshal(v, &key) != nil || !bytes.Equal(k[1:], key.StorageHash) || key.ID != base64.RawURLEncoding.EncodeToString(k[1:9]) {
			return invalid
		}
		switch key.Mode {
		case auth.ModeFull, auth.ModeObserve, auth.ModeWrite, auth.ModeAppend:
		default:
			return invalid
		}
		vault = key.Vault
		index := append([]byte{p + 1}, vault...)
		index = append(index, 0)
		index = append(index, k[1:9]...)
		if err := d.own(prefix.APIKeyVaultIdx, index, k[9:]); err != nil {
			return err
		}
		if _, err := d.owner(prefix.APIKeyVaultIdx, index); err != nil {
			return invalid
		}
		r.Family = "mk_"
		if p == prefix.Capability {
			var cap auth.Capability
			if json.Unmarshal(v, &cap) != nil || cap.ExpiresAt == nil {
				return invalid
			}
			r.Family = "cap_"
		}
	case prefix.APIKeyVaultIdx, prefix.CapabilityVaultIdx:
		if len(k) < 11 || len(v) != 16 || k[len(k)-9] != 0 || !bytes.Equal(k[len(k)-8:], v[:8]) {
			return invalid
		}
		vault = string(k[1 : len(k)-9])
		r.Family = "APIKeyVaultIdx"
		primary := prefix.APIKey
		if p == prefix.CapabilityVaultIdx {
			r.Family = "CapabilityVaultIdx"
			primary = prefix.Capability
		}
		data, err := get(d.source, append([]byte{primary}, v...))
		if errors.Is(err, pebble.ErrNotFound) && primary == prefix.APIKey && d.version.Migration < 3 {
			data, err = get(d.source, append([]byte{prefix.Coherence}, v...))
		}
		var key auth.APIKey
		if err != nil || json.Unmarshal(data, &key) != nil || key.Vault != vault {
			return invalid
		}
		r.Disposition = Rebuild
	}
	if vault == "" {
		return invalid
	}
	ws, err := d.owner(prefix.VaultMeta, []byte(vault))
	if err != nil {
		return err
	}
	if ws == nil {
		fallback := keys.VaultPrefix(vault)
		registration, lookupErr := get(d.source, keys.VaultMetaKey(fallback))
		if lookupErr == nil && string(registration) != vault {
			return invalid
		}
		if lookupErr != nil && !errors.Is(lookupErr, pebble.ErrNotFound) {
			return lookupErr
		}
		ws = fallback[:]
	}
	r.Vault = ws
	return nil
}
