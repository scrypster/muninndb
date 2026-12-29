package logging_test

import (
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/logging"
)

func TestRingBuffer_ReadAfterZeroReportsDroppedGap(t *testing.T) {
	rb := logging.NewRingBuffer(3, nil)
	for i := range 10 {
		rb.Add(logging.LogEntry{
			Level: "INFO",
			Time:  time.Now().UTC(),
			Msg:   "entry",
			Attrs: map[string]string{"i": string(rune('0' + i))},
		})
	}
	entries, dropped, nextSeq := rb.ReadAfter(0, 10)
	if dropped != 7 {
		t.Fatalf("ReadAfter(0) dropped = %d, want 7 (seqs 1..7 dropped when oldest retained is 8)", dropped)
	}
	if len(entries) != 3 {
		t.Fatalf("ReadAfter(0) returned %d entries, want 3", len(entries))
	}
	if entries[0].Seq != 8 || entries[2].Seq != 10 {
		t.Fatalf("ReadAfter(0) seqs = [%d..%d], want [8..10]", entries[0].Seq, entries[2].Seq)
	}
	if nextSeq != 10 {
		t.Fatalf("ReadAfter(0) nextSeq = %d, want 10", nextSeq)
	}
}
