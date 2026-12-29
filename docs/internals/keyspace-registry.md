# Pebble keyspace registry

The [v2 registry](../../internal/v2/prefix/registry.go) assigns each top-level byte
and record kind an owner, a lifecycle class and policies for clearing, export and
snapshots. Use the [key builders](../../internal/v2/prefix/keys.go) and
[domain keys](../../internal/v2/prefix/domain.go) for reads, writes and scan bounds.

| Byte   | Scope   | Contents                                                  | Snapshot      |
| ------ | ------- | --------------------------------------------------------- | ------------- |
| `0x46` | Node    | Active dataset and node root                              | Excluded      |
| `0x47` | Upgrade | Migration ledger and import provenance                    | Excluded      |
| `0x48` | Dataset | Vault directory, credentials, configuration and bulk jobs | Included      |
| `0x49` | Node    | Replication entries, chain proofs, halt and progress      | Metadata only |
| `0x4A` | Node    | Provider health                                           | Excluded      |
| `0x4B` | Upgrade | Staging scratch space                                     | Excluded      |
| `0x50` | Vault   | Authoritative memories, graph, lineage and vectors        | Included      |
| `0x51` | Vault   | Derived indexes, keyword ledgers and vector deltas        | Included      |
| `0x52` | Vault   | Receipts, leases, labels, calibration and work state      | Included      |
| `0x53` | Vault   | Local HNSW manifests and chunks                           | Excluded      |

A vault key starts with the class byte, then the 16-byte dataset, vault and
incarnation identifiers, then the kind byte. Reusing a name must never make a
previous incarnation visible. Use `PrefixUpperBound` for the exclusive end of
a scan, including when the prefix ends in one or more `0xFF` bytes.

A vault export carries authoritative data. Import rebuilds derived indexes.
Private state and local graph images stay out of the export. Replication
snapshots have a separate policy because a follower must resume work and
recognize retries after installation.

## Reading v1 data

The [legacy registry](../../internal/prefix/prefix.go) and
[v1 keys](../../internal/storage/keys/keys.go) describe records in the original
database. Its eight-byte vault prefix cannot identify a v2 incarnation.
The [upgrade reader](../../internal/v2/upgrade/v1reader.go) interprets these
records while staging a separate dataset. Legacy entity and replication
discriminators live in [storage/migrate](../../internal/storage/migrate).
Allocate new kinds in the v2 registry.
