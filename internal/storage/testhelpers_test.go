package storage

import (
	"testing"
)

func TestDigestFlagConstants_SyncWithPluginPackage(t *testing.T) {
	const (
		canonicalDigestClassified uint16 = 0x20
		canonicalDigestSummarized uint16 = 0x40
	)
	if digestClassifiedFlag != canonicalDigestClassified {
		t.Errorf("digestClassifiedFlag = 0x%02x, want 0x%02x (plugin.DigestClassified)", digestClassifiedFlag, canonicalDigestClassified)
	}
	if digestSummarizedFlag != canonicalDigestSummarized {
		t.Errorf("digestSummarizedFlag = 0x%02x, want 0x%02x (plugin.DigestSummarized)", digestSummarizedFlag, canonicalDigestSummarized)
	}
}
