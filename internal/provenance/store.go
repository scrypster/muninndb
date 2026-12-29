package provenance

// originOperations are the operations that bring an engram into being: a
// first write, and the new version an evolve writes under a new id. The list is
// closed on purpose. An operation it does not name is never taken for an
// engram's origin, so a kind of update added later cannot be mistaken for one;
// the cost of forgetting to add a new creating operation here is an origin
// reported as unknown, not a wrong one. (The feedback label reader in the
// engine keeps the same two names.)
var originOperations = map[string]struct{}{
	"create": {},
	"evolve": {},
}

// IsOriginOperation reports whether op records the write that brought an
// engram into being, as opposed to anything done to it afterwards.
func IsOriginOperation(op string) bool {
	_, ok := originOperations[op]
	return ok
}
