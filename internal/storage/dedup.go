package storage

type DuplicateCluster struct {
	Survivor   ULID
	Duplicates []ULID
}

type DuplicateMerge struct {
	Archived int
	Tags     *TagChange
}
