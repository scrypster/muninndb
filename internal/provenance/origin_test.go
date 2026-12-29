package provenance

import (
	"testing"
)

func TestIsOriginOperation_IsAClosedList(t *testing.T) {
	for _, op := range []string{"create", "evolve"} {
		if !IsOriginOperation(op) {
			t.Errorf("%q must be a creating operation", op)
		}
	}
	for _, op := range []string{"update-meta", "update-relevance", "update-trust", "stamp-valid-until", "update-tags", "merge", "promote", ""} {
		if IsOriginOperation(op) {
			t.Errorf("%q must not be a creating operation", op)
		}
	}
}
