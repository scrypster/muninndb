# Working on MuninnDB

Make the requested behavior work through the interface the user calls. MuninnDB
is a Go memory engine backed by Pebble. Memories strengthen with use and fade
over time. When changing recall, check which memories come back and in what
order. A learned association can displace a better match even when the result
count stays the same.

## Find the relevant contract

Check your branch and compare it with the current `develop` before relying on
an issue's description. Follow the request from the affected interface to the
code that owns the behavior. Reuse an existing mechanism where it fits.

- Check the [invariants](docs/internals/invariants.md) for cognition, storage
  and security. For recall and learning, start in `internal/engine/`. The
  [decision record](docs/internals/decision-record.md) explains which approaches
  have already been measured and what failed.
- For storage changes, check `internal/storage/` and the
  [keyspace registry](docs/internals/keyspace-registry.md) before assigning a
  Pebble prefix.
- Use the [cross-surface checklist](docs/internals/drift-and-obligations.md)
  to find related changes and tests. For example, a preset change in
  `internal/auth/plasticity.go` also affects the web console. Test how a
  derived preset differs from its base.

## Preserve these boundaries

- Honor the configured provider, model, vault dimensions and preset. Report
  invalid configuration explicitly. If the embedder times out, fails or returns
  an empty or all-zero vector for a nonblank query, preserve BM25 keyword
  results and report why semantic search degraded.
- Derive calibration from each vault's data or allow a per-vault override.
  Don't turn a threshold measured on one corpus into a universal constant.
- Reject invalid credentials. Keep capability tokens separate from API keys
  so a capability can't mint another credential. Distinguish advisory controls
  such as memory leases from access checks.
- MCP tool visibility is a display preference. An unknown toolset header falls
  back to the server setting, and an unknown server setting defaults to the
  full list. Enforce permissions when the tool is called.
- Keep real vault, client and host names out of public files, filenames,
  commits and pull requests. Report measurements using “a production vault.”
  Omit AI attribution from commits, pull requests, issues and code comments.

## Verify and report

For a bug fix, reproduce the failure before the change and rerun the same
case afterward. Use the smallest test that exercises the affected path.
For asynchronous work, [drain the relevant workers](docs/internals/testing-hermeticity.md)
before asserting on their output.

For Go changes, run `make fetch-assets` if the embedding assets are missing.
Run `make build` and `go vet -tags localassets ./...`. Check changed Go files
with `gofmt -l` using the Go version in `go.mod`. Run
`go test -tags localassets` on the affected packages. Add
`-race` for storage, background workers, replication or MCP session state.
For documentation, check the rendered text, links and examples against the
current checkout.

Follow [the contribution guide](CONTRIBUTING.md) for pull requests into
`develop`. Keep each change independently reviewable and link the relevant
RFC when one exists. Lead with the result. Give the commands you ran, what
you observed, and anything deferred or unverified. Include negative results.
