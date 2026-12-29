package storage

type PendingRange struct {
	Workspace    [8]byte
	IDs          []ULID
	Exclude      uint16
	lower, upper []byte
}

type PendingWork struct {
	Total  int64
	Ranges []PendingRange
}

const (
	legacyDigestEmbedFailed   uint16 = 0x80
	legacyDigestEnrichFailed  uint16 = 0x100
	digestEnrichFlag          uint16 = 0x04
	digestEntitiesFlag        uint16 = 0x08
	digestRelationshipsFlag   uint16 = 0x10
	digestEnrichmentStageMask uint16 = digestEntitiesFlag | digestRelationshipsFlag | digestClassifiedFlag | digestSummarizedFlag
	digestVaultScopedMask     uint16 = digestEnrichFlag | digestEnrichmentStageMask | legacyDigestEnrichFailed
	digestStateEncodedLen            = 2 + 4*8
)

type DigestStageRevs struct {
	Entities       uint64
	Relationships  uint64
	Classification uint64
	Summary        uint64
}
