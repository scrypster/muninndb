package storage

import (
	"unsafe"

	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/policy"
)

type PreparedBatch struct {
	commands []Prepared
	kind     commandKind
	class    policy.OpClass
	size     int64
	prio     PriorityClass
}

func (b *PreparedBatch) isPrepared() bool                { return b != nil && len(b.commands) > 0 }
func (b *PreparedBatch) preparedKind() commandKind       { return b.kind }
func (b *PreparedBatch) requiredOpClass() policy.OpClass { return b.class }
func (b *PreparedBatch) priority() PriorityClass         { return b.prio }
func (b *PreparedBatch) estimatedBytes() int64           { return b.size }
func (b *PreparedBatch) cloneOwned() Prepared {
	cp := *b
	cp.commands = make([]Prepared, len(b.commands))
	for i, c := range b.commands {
		cp.commands[i] = c.cloneOwned()
	}
	return &cp
}

func PrepareBatch(commands ...Prepared) (*PreparedBatch, error) {
	b := &PreparedBatch{size: int64(unsafe.Sizeof(PreparedBatch{}))}
	var supersedes map[[16]byte]*PreparedLink
	for _, c := range commands {
		if c == nil || !c.isPrepared() {
			return nil, ErrInvalidRequest
		}
		switch c.(type) {
		case *PreparedBatch, *PreparedCreateVault, *PreparedClearVault, *PreparedDeleteVault, *PreparedRenameVault:
			return nil, ErrInvalidRequest
		}
		kind := c.preparedKind()
		if !localCommand(kind) && !datasetCommand(kind) {
			kind = cmdDomain
		}
		if len(b.commands) > 0 && b.kind != kind {
			return nil, ErrInvalidRequest
		}
		b.kind = kind
		b.class = max(b.class, c.requiredOpClass())
		b.prio = max(b.prio, c.priority())
		b.size = addSaturatingBytes(b.size, addSaturatingBytes(c.estimatedBytes(), int64(unsafe.Sizeof(c))))
		if b.size > DefaultMaxSingleCommandBytes {
			return nil, ErrTooLarge
		}
		owned := c.cloneOwned()
		switch cmd := owned.(type) {
		case *PreparedLink:
			if cmd.relType == codec.RelSupersedes {
				if supersedes == nil {
					supersedes = make(map[[16]byte]*PreparedLink)
				}
				if supersedes[cmd.targetID] == nil {
					supersedes[cmd.targetID] = cmd
				}
			}
		case *PreparedStampValidUntil:
			stamp := cmd.input
			if link := supersedes[stamp.id]; link != nil {
				if stamp.onlyIfOpen {
					link.effectiveAtNs = stamp.until
				}
				delete(supersedes, stamp.id)
			}
		}
		b.commands = append(b.commands, owned)
	}
	if !b.isPrepared() {
		return nil, ErrInvalidRequest
	}
	return b, nil
}
