# Contributing to MuninnDB

**Let's build the memory layer for agents together.**

MuninnDB exists for the AI agent community — indie hackers wiring up Claude, researchers experimenting with cognitive architectures, or anyone who wants better long-term memory in their tools. Your input makes it better.

The project is under the [Business Source License 1.1](LICENSE) and has a provisional patent on the core cognitive primitives. Those exist to protect the project so we can keep developing it full-time and prevent big-tech forks from closing the open vision. **Normal use, modifications, and contributions are welcome and encouraged.** All contributions are licensed under the same BSL 1.1 (see [CLA](CLA.md)).

---

## How to Contribute

1. **Bug reports or ideas** — Open an issue. Even a one-line "this broke my agent workflow" helps.
   **Security vulnerabilities are the exception — please don't open a public issue.** See
   [SECURITY.md](.github/SECURITY.md) and report it privately.
2. **Code changes** — Fork, make the change, open a PR.
   - Small fixes (typos, docs, tests) → we'll merge quickly.
   - New features (extra embedders, SDK improvements, UI) → open an issue first so we can align on the cognitive model.
3. **Documentation** — Improving examples, adding recipes, or translating → always valuable.
4. **Testing** — Run MuninnDB on your workloads and share results. Real-world numbers help.

**Development setup:** Clone the repo, then build and run from source:

```bash
git clone https://github.com/scrypster/muninndb
cd muninndb
make web
go run ./cmd/muninn/... start
```

See the [README](README.md) for full install options and configuration.

## Running Tests

Basic unit tests (no assets required):

```bash
go test ./...
```

Tests requiring embedded ML assets (download first):

```bash
make fetch-assets
go test -tags localassets ./...
```

---

## Keeping real names out of a public repo

MuninnDB is public. Vault, client, and host names may be _measured against_ — the numbers
are the point — but never _named_ in what ships (see `CLAUDE.md`). `scripts/check-leak-tells.sh`
is a public, structural check for the decidable shapes a leaked identifier tends to take (an
`.internal` hostname, an AWS instance id, an "our/on the &lt;Name&gt; ..." phrase) in lines
_added_ by your change. It runs in CI automatically (part of the Shellcheck job) and you can
install it as a local pre-commit hook:

```bash
bash scripts/check-leak-tells.sh --install-hook   # opt-in; not enabled by default
bash scripts/check-leak-tells.sh --selftest       # exercise it against inline fixtures
```

It has no denylist — a denylist of real names can't live in a public repo without publishing
the very thing it exists to prevent — so it can only catch identifiers with a structural tell.
A bare project-internal codename with no such marker will pass through undetected; reading
your own diff before committing is still the actual check. If it flags a false positive,
`ALLOW_LEAK_TELLS=1 git commit …` bypasses it (logged, and still worth a second look).

## Branch Model (Git Flow)

We use a **develop → main** flow:

| Branch                        | Purpose                                                          |
| ----------------------------- | ---------------------------------------------------------------- |
| `main`                        | Production-ready code. Only updated when we release.             |
| `develop`                     | Integration branch. All feature/fix work is merged here first.   |
| `feature/*`, `fix/*`, `bug/*` | Short-lived branches for your work. Merge into `develop` via PR. |

**Flow:**

1. **Start from `develop`:**  
   `git checkout develop && git pull origin develop`  
   Create your branch: `feature/my-thing`, `fix/issue-123`, or `bug/crash-on-x`.

2. **Work and push:**  
   Commit, push your branch, open a **pull request into `develop`**.

3. **CI must pass:**  
   The PR will run our CI (build, tests, Windows smoke, Python SDK). Fix any failures.

4. **Merge into `develop`:**  
   Once the PR is approved (if required) and CI is green, merge. Do **not** push directly to `develop` or `main`.

5. **Releases:**  
   When we're ready to release, we merge `develop` into `main` (via PR) and push a version tag (e.g. `v0.2.4`). That triggers builds, PyPI publish, PHP Packagist sync, and GitHub Release.

## Summary

- **feature/fix/bug** → open PR → **develop**
- **develop** → open PR → **main** (when releasing)
- **Tag on main** → release artifacts and package publishes

---

## Legal

By contributing, you agree that your contributions will be licensed under the [Business Source License 1.1](LICENSE) and that you have read our [Contributor License Agreement](CLA.md).
