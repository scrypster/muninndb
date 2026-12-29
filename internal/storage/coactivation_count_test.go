package storage

import (
	"encoding/binary"
	"math"
	"testing"
)

// TestCoActivationCount_LegacyValueDecodesAsZero verifies that a 22-byte legacy
// association value (without the CoActivationCount field) decodes with count=0.
func TestCoActivationCount_LegacyValueDecodesAsZero(t *testing.T) {
	// Construct a 22-byte legacy value by hand (the old format).
	// relType=1, confidence=0.9, createdAt nanos=0, lastActivated=0, peakWeight=0.5
	var legacy [22]byte
	// relType (bytes 0-1): RelSupports = 1
	binary.BigEndian.PutUint16(legacy[0:2], uint16(RelSupports))
	// confidence (bytes 2-5): 0.9 as float32 bits big-endian
	binary.BigEndian.PutUint32(legacy[2:6], math.Float32bits(0.9))
	// createdAt nanos (bytes 6-13): 0 (zero time)
	binary.BigEndian.PutUint64(legacy[6:14], 0)
	// lastActivated (bytes 14-17): 0
	binary.BigEndian.PutUint32(legacy[14:18], 0)
	// peakWeight (bytes 18-21): 0.5 as float32 bits big-endian
	binary.BigEndian.PutUint32(legacy[18:22], math.Float32bits(0.5))

	_, _, _, _, _, coActivationCount, _ := decodeAssocValue(legacy[:])
	if coActivationCount != 0 {
		t.Errorf("legacy 22-byte value: CoActivationCount got %d, want 0", coActivationCount)
	}
}
