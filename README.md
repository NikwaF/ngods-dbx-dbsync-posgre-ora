# DB Git Sync (`io.ngods.dbsync`)

Sync **PostgreSQL** and **Oracle 11g+** database schema objects (`tables`, `views`, `materialized_views`, `indexes`, `triggers`, `procedures`, `functions`, `packages`, `package_bodies`, `sequences`, `types`) to a local Git repository with realtime DDL detection, VS Code-style staging/diffing, **2-Way Drift Detection & Deploy Preview (Git → DB)**, Branch-Env Guard, and instant fuzzy search.

## Features

- **DB → Local Git Sync:** Server-side delta fingerprinting (PostgreSQL per-type MD5, Oracle `ALL_OBJECTS.LAST_DDL_TIME`), auto-pagination (`LIMIT 5000 OFFSET` / Oracle `ROWNUM`), byte-chunked streaming (`<=180 KB`), 8-worker parallel writes, Safe Delete Guard + Mass-Delete Sanity Guard, and dual-listener `● Live` realtime auto-sync via `host.observe:queries`.
- **Source Control UI:** Virtual-scrolling `STAGED` / `CHANGES` lists (tested at ~29.6k PG objects & ~16.7k Oracle objects), lazy unified SQL diff viewer, branch switcher, remote manager (`origin`), Fetch/Pull/Push, Conventional Commits suggestion + optional `host.ai` summary, and Branch-Env Guard.
- **2-Way Drift Detection & Deploy Preview (Phase 4):** Click **`↑ Deploy`** to detect local Git → DB drift (`modified`, `added`, `deleted`), generate dependency-ordered migration SQL (`CREATE OR REPLACE`, column-level `ALTER TABLE` diffs vs `git HEAD`, Oracle PL/SQL `/` terminators, optional `BEGIN; … COMMIT;` for PG, safe commented `DROP` default), enforce Branch-Env Guard, copy to clipboard, or export to `migrations/*.sql`.
  > **Note on Host API safety:** DBX `host.data:read` is strictly read-only. Execute the generated migration SQL in a **DBX SQL Editor** tab, then click **Verify / Re-sync DB** (or let `● Live` auto-sync reconcile).
- **Cross-Platform OS Keyring (`backend/internal/creds`):** Native helper ready for Windows Credential Manager (`advapi32.dll`), macOS Keychain (`security -i` via stdin), and Linux Secret Service (`secret-tool` via stdin). Secrets are never passed on process argv or returned to the UI.
- **Deferred — Direct Driver Fallback:** Background polling via `pgx/v5` and pure-Go `go-ora/v2` (using `internal/creds`) is intentionally deferred; see the full architecture spec in [docs/PLAN.md](docs/PLAN.md).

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
