package storage

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/stretchr/testify/require"
)

func TestKeywordSearchReadFault(t *testing.T) {
	for _, tc := range []struct {
		name       string
		warmStats  bool
		warmTermDF bool
	}{
		{name: "corpus statistics", warmTermDF: true},
		{name: "term frequency", warmStats: true},
		{name: "posting iterator", warmStats: true, warmTermDF: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var armed atomic.Bool
			var faults atomic.Int32
			env := newTestEnv(t, func(opts *Options) {
				opts.FS = errorfs.Wrap(opts.FS, errorfs.InjectorFunc(func(op errorfs.Op, path string) error {
					if op == errorfs.OpFileReadAt && strings.HasSuffix(path, ".sst") && armed.CompareAndSwap(true, false) {
						faults.Add(1)
						return errorfs.ErrInjected
					}
					return nil
				}))
			})
			var content strings.Builder
			for i := range 256 {
				fmt.Fprintf(&content, "term%d ", i)
			}
			id := [16]byte{1}
			submit := domainSubmit(t, env.store, env.full)
			submit(PrepareRemember(RememberInput{ID: id, Concept: "apricot", Content: content.String()}, env.clock))
			require.NoError(t, env.store.db.Flush())
			keywords := domainPin(t, env.store, env.read).Keywords()
			if tc.warmStats {
				_, err := keywords.Stats()
				require.NoError(t, err)
			}
			if tc.warmTermDF {
				df, found, err := keywords.TermDF("apricot")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, uint64(1), df)
			}

			armed.Store(true)
			_, err := keywords.Search("apricot", 1)
			require.Equal(t, int32(1), faults.Load())
			require.ErrorIs(t, err, errorfs.ErrInjected)

			hits, err := keywords.Search("apricot", 1)
			require.NoError(t, err)
			require.Len(t, hits, 1)
			require.Equal(t, id, hits[0].ID)
		})
	}
}
