package storage

const DigestEntitiesFlag = 0x08

type EntityStage struct {
	Records  []EntityRecord
	Source   string
	Explicit bool
}
