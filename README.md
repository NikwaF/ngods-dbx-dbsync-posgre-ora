# DB Git Sync (`io.ngods.dbsync`)

Sync **PostgreSQL** and **Oracle 11g+** database schema objects (`tables`, `views`, `materialized_views`, `indexes`, `triggers`, `procedures`, `functions`, `packages`, `package_bodies`, `sequences`, `types`) to a local Git repository with realtime DDL detection, VS Code-style staging/diffing, **shared `.dbsync.lock` team baseline (skip initial full sync)**, **2-Way Drift Detection & Deploy Preview (Git → DB)**, Branch-Env Guard, and instant fuzzy search.

## Features

- **DB → Local Git Sync:** Server-side delta fingerprinting (PostgreSQL per-type MD5, Oracle `ALL_OBJECTS.LAST_DDL_TIME`), auto-pagination (`LIMIT 5000 OFFSET` / Oracle `ROWNUM`), byte-chunked streaming (`<=180 KB`), 8-worker parallel writes, Safe Delete Guard + Mass-Delete Sanity Guard, and dual-listener `● Live` realtime auto-sync via `host.observe:queries`.
- **Portable Team Lockfile (`.dbsync.lock`):** Sorted 1-line-per-object TSV committed alongside `.dbsync.json` (enabled by default; toggleable via `"lockfile": true|false`). Contains no local-only data (`connectionId`, `workspaceId`, or local folder paths), so teammates can use different DBX connection profile names and folders, clone the repo, and skip the initial full sync completely.
  - **Commit-synced:** Committing in the plugin automatically updates `.dbsync.lock` only for staged `.sql` files (keeps selective `My Changeset` commits clean).
  - **Auto-hydrate & smart-merge:** Fresh clones populate local state & Fuzzy Index immediately; after `git pull` / branch switch, clean paths update from `.dbsync.lock` while dirty/uncommitted local edits are preserved.
  - **Existing repos / CLI fallback:** Use **`Generate / Sync .dbsync.lock`** in *Settings → Repository & Git* (or the dismissible top banner when `.dbsync.lock` is missing).
- **Source Control UI:** Resizable split pane, theme-aware Light/Dark DBX tokens, virtual-scrolling `STAGED` / `MY CHANGESET` / `EXTERNAL DB` lists (tested at ~38k PG objects & ~16.7k Oracle objects), Flat/Grouped toggle, optimistic stage/unstage queue, virtualized Unified & Side-by-Side SQL diff viewer, fzf-style searchable **Workspace Picker (`Ctrl+Shift+O`)**, **Fuzzy Finder (`Ctrl+K`/`Ctrl+P`)** with live SQL preview, branch switcher, remote manager (`origin`), Fetch/Pull/Push, Conventional Commits suggestion + optional `host.ai` summary, and Branch-Env Guard.
- **Large-Repo Git Reliability:** Single-process `--pathspec-from-file=- --pathspec-file-nul` operations, O(1) `git ls-files --stage -z` attribution/drift checks, `-c gc.auto=0` on commit/pull/fetch, byte-chunked `bulkStage`/`bulkUnstage`/`discard` (`<=150 KB` per RPC), split Commit & Push RPCs, and fast `Push()` using `rev-parse` instead of full `git status`.
- **2-Way Drift Detection & Deploy Preview:** Click **`↑ Deploy`** to detect local Git → DB drift (`modified`, `added`, `deleted`) in `<1s`, grouped by deploy execution order (`1. Types & Sequences` → `7. Drops`), generate safe migration SQL (`CREATE OR REPLACE`, column-level `ALTER TABLE` diffs vs `git HEAD`, Oracle PL/SQL `/` terminators, optional `BEGIN; … COMMIT;` for PG, safe commented `DROP` default), click any item to jump & highlight its SQL block or inspect `Item Diff`, copy SQL, or export to `migrations/*.sql`.
  > **Note on Host API safety:** DBX `host.data:read` is strictly read-only. Execute the generated migration SQL in a **DBX SQL Editor** tab, then click **Verify / Re-sync DB** (or let `● Live` auto-sync reconcile).
- **Cross-Platform OS Keyring (`backend/internal/creds`):** Native helper ready for Windows Credential Manager (`advapi32.dll`), macOS Keychain (`security -i` via stdin), and Linux Secret Service (`secret-tool` via stdin). Secrets are never passed on process argv or returned to the UI.
- **Deferred — Direct Driver Fallback:** Background polling via `pgx/v5` and pure-Go `go-ora/v2` (using `internal/creds`) is intentionally deferred; see the full architecture spec in [docs/PLAN.md](docs/PLAN.md).

## Keyboard Shortcuts

| Shortcut | Action |
| :--- | :--- |
| `Ctrl+Shift+O` (`Cmd+Shift+O`) | Toggle fzf-style **Workspace Picker** |
| `Ctrl+K` / `Ctrl+P` | Open **Fuzzy Finder** (objects & SQL content) |
| `↑` / `↓` or `j` / `k` | Navigate changes list |
| `Space` / `s` | Stage / Unstage selected file(s) |
| `/` | Focus changes filter input |
| `r` | Refresh Git status |
| `Ctrl+Enter` | Commit staged changes |
| `Ctrl+Shift+Enter` | Commit & Push staged changes |
| `Esc` | Close active popover / clear multi-select |

> Inside **Workspace Picker**: type multi-token fuzzy queries (e.g. `pg oti prod`), navigate with `↑`/`↓` or `Ctrl+N`/`Ctrl+P`, press `Enter` to switch, `Esc` to close.

## Team Onboarding & Docs

- [docs/TEAM_GUIDE.md](docs/TEAM_GUIDE.md) — Panduan penggunaan harian & onboarding tim (`.dbsync.lock` tanpa initial sync, workflow `My Changeset` vs `External DB`, hapus workspace, troubleshooting).
- [docs/PLAN.md](docs/PLAN.md) — Detail arsitektur, kontrak RPC sidecar, schema `.dbsync.json`, strategi performa, dan riwayat rilis.
- [docs/HANDOFF.md](docs/HANDOFF.md) — Konteks pengembangan, toolchain lokal, gotchas, dan langkah berikutnya.

## Develop

With Node.js 22+ and Go 1.22+ installed, run the browser development host without DBX:

```bash
npm install
npm run check
npm run build
npx -y @dbx-app/plugin-cli dev --path . --port 5190
```

Run Go unit tests:

```bash
cd backend && go test -v ./...
```

Build an installable `.dbxp` candidate for the current platform:

```bash
npx -y @dbx-app/plugin-cli package .
```

Outputs unsigned `<id>-<version>-<target>.dbxp` + `.artifact.json` into `dist/`.

> DBX renders plugin UIs in a sandboxed iframe where `window.alert`, `window.confirm`, and `window.prompt` are disabled — always use `src/lib/ConfirmDialog.svelte`.

## CI & Cross-Platform Release (`dbx-store`)

- **CI (`.github/workflows/ci.yml`):** Runs frontend `svelte-check` & `vite build`, Go unit tests on `ubuntu-latest` / `windows-latest` / `macos-latest`, and cross-compiles `windows/amd64`, `linux/amd64`, `darwin/amd64`, and `darwin/arm64` sidecar binaries.
- **Release (`.github/workflows/plugin-release.yml`):** Triggered on GitHub Release publish; calls `t8y2/dbx/.github/workflows/plugin-release-reusable.yml@plugin-cli-v0.1.11` to build unsigned multi-platform `.dbxp` candidates, `.artifact.json`, and `release-candidates.json`.
- **Signing & Trust Model:** Plugin authors **do not** store or manage official Ed25519 signing keys. Submit one candidate PR against **`t8y2/dbx-store:main`** with the release and `release-candidates.json` URL (or rely on `autoUpdate: true` once registered). After review, DBX Store signs approved packages with the official Ed25519 repository key.
- **Store Metadata (`.dbx-store.json`):** Holds listing name, description, icon, license, `tags`, `releaseNotes`, and localizations (`id-ID`, `zh-CN`). Update `releaseNotes` before every release tag.
- **Private / Enterprise Self-Distribution (Optional):** For internal distribution outside `dbx-store`, you may generate a local keypair with `dbx-plugin keygen` and sign locally without committing private keys to Git.
