package storage

import (
	"strings"
)

// SplitRawTagKV splits a tag on its FIRST ':' into (tagKey, value). Only tags
// containing ':' get a raw-tag-range index entry — this gates the index to
// key:value shaped tags (e.g. "due:2026-07-27") to bound write-amplification;
// bare tags (e.g. "important") never get a 0x2C entry.
func SplitRawTagKV(tag string) (tagKey, value string, ok bool) {
	idx := strings.IndexByte(tag, ':')
	if idx < 0 {
		return "", "", false
	}
	return tag[:idx], tag[idx+1:], true
}
