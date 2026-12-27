# DB Git Sync (`io.ngods.dbsync`) — Detailed Plan & Architecture

Plugin resmi **DBX** (`https://dbxio.com` / `t8y2/dbx`) untuk sinkronisasi objek database (**PostgreSQL** & **Oracle**) ke repositori Git lokal secara terstruktur, cepat, aman, dan dilengkapi UI Source Control ala VS Code serta Fuzzy Finder instan.

---

## 1. Tujuan & Keputusan Desain Utama

| Area | Keputusan |
| :--- | :--- |
| **Platform** | DBX Desktop (`>=0.6.0`, teruji di `0.6.83-beta.20261216.1`), Host API `^1.4`, paket `.dbxp` |
| **Plugin ID & Nama** | `io.ngods.dbsync` — **DB Git Sync** |
| **Database Engine** | **PostgreSQL** (teruji enterprise ~29.637 objek) & **Oracle Database 11g+** (teruji enterprise ~16.756 objek) |
| **Arah Sync** | **2-Way**: 1) **DB → Local Git** (realtime & full delta sync) · 2) **Local Git → DB Deploy** (drift detection, safe migration SQL generator, column-level table diff vs `git HEAD`, export `migrations/*.sql`, verify/re-sync via read-only Host API) |
| **Pemicu Sync** | Event-driven realtime (`host.observe:queries` → `host/observation` + debouncer 400ms), tombol **Sync Now**, dan polling background opsional (default off) |
| **Cakupan Objek** | `tables`, `views`, `materialized_views`, `indexes`, `triggers`, `procedures`, `functions`, `packages`, `package_bodies`, `sequences`, `types` |
| **Struktur Folder** | Single-DB: `<schema>/<type>/<name>.sql` · Multi-DB (PG): `<database>/<schema>/<type>/<name>.sql` · Overload PG: `<name>__<sig>.sql` · Trigger PG: `<tabel>__<trigger>.sql` · Bentrok huruf besar/kecil PG: `<name>~<hash>.sql` · Opsional prefix `baseDir` |
| **Normalisasi DDL** | Portable DDL (strip `TABLESPACE`, `STORAGE`/`PCTFREE`/`SEGMENT CREATION`, `OWNER TO`, `EDITIONABLE`, normalkan LF, jaga indentasi asli body routine) |
| **Objek di-DROP** | Auto-delete file lokal yang pernah di-track (**Safe Delete Guard**: hanya saat full reconcile selesai `complete=true` tanpa error/truncation) |
| **Filter Scope (4-Level)** | 1) Koneksi opt-in · 2) `databases` whitelist (PG) · 3) `databaseSchemas` per-DB / `schemas` include-exclude + default system schemas · 4) `objects.types` & `include/excludePatterns` |
| **Git Flow & Auth** | System `git` CLI (mewarisi SSH key, Git Credential Manager, `~/.gitconfig`), `init` / `clone` / existing repo, staging selektif, lazy diff, commit & push, branch switcher + Fetch/Pull, **Branch-Env Guard** |
| **Commit Message** | Rule-based Conventional Commits otomatis + tombol opsional **AI Summarize** via `host.ai` |
| **Akses DB & Kredensial** | Utamakan **DBX Host API (`host.data:read`)** tanpa password mentah; helper native OS Keyring cross-platform (`advapi32.dll` Windows, `security -i` macOS Keychain, `secret-tool` Linux libsecret) sudah siap untuk Direct Driver Fallback (lihat bagian Roadmap/Deferred) |
| **Split Config & Lockfile** | Shared team config di `.dbsync.json` + portable baseline di `.dbsync.lock` (TSV terurut 1 baris/objek, aktif default, commit-synced, auto-hydrate & smart-merge untuk shared DB) · mapping lokal & cache di `DBX_PLUGIN_DATA_DIR` (tidak pernah di-commit) |
| **Tech Stack** | **Go Sidecar** (`dbx-plugin-sdk` Go, stdlib minimal deps) + **Svelte 5 / TypeScript / Vite** |
| **Performa & Pencarian** | Streaming chunk `<=180 KB`, auto-pagination `LIMIT 5000 OFFSET`, 8-worker parallel disk write, in-memory state cache, capped UI changes list (`250`), dan **Fuzzy Finder (`Ctrl+K`/`Ctrl+P`)** in-memory (<20ms @ 10k objek) + parallel SQL text search |

---

## 2. Arsitektur Sistem & Alur Data

```text
DBX Desktop (Host)
├── SQL / Object Editor ──(query.finished)──► host/observation notification ──► Go Sidecar Debouncer (400ms)
│                                                                               └── emits dbsync/ddlDetected ──► UI
├── Host API (window.dbxPlugin)
│   ├── host.connections:read   → daftar koneksi bebas kredensial
│   ├── host.data:read          → 1 read-only SQL statement (consent per koneksi, max 5000 row / 60s)
│   ├── host.observe:queries    → stream DDL query.finished (SQL cap 16 KiB)
│   ├── host.ai                 → opsional generate commit message (konfirmasi user)
│   └── host.storage / events   → komunikasi UI ↔ sidecar (stdio-jsonl)
└── Plugin Workbench Tab (Svelte 5 + Vite)
    ├── App.svelte              → Source Control UI + Branch Switcher + Lock Banner + Opt-in Sync Log Drawer
    ├── WorkspacePicker.svelte  → fzf-style searchable workspace switcher (Ctrl+Shift+O)
    ├── api.ts                  → Orchestrator queryData, pagination, byte-chunk streaming & Git path chunking
    ├── FuzzyFinder.svelte      → Ctrl+K/Ctrl+P object fuzzy index + type chips + parallel SQL search & live preview
    ├── DiffViewer.svelte       → Virtualized Unified/Side-by-Side SQL diff & hunk nav
    ├── DeployModal.svelte      → Fase 4 Git → DB drift (deploy-order phases), SQL highlight, Item Diff & export
    ├── SettingsModal.svelte    → 3-tab editor (Repository & Git + .dbsync.lock, DB Scope, Sync & Guards)
    ├── ConfirmDialog.svelte    → Dialog in-page (pengganti window.confirm/alert yang diblok sandbox)
    ├── Icon.svelte / theme.css → Uniform SVG icon set & theme-aware Light/Dark DBX tokens
    └── pathUtils.ts / sqlHighlight.ts → Name-first path parser (incl. LOCK/CFG) & SQL tokenizer
```

### Kontrak Manifest & Permissions (`manifest.json`)
- `engines`: `dbx >= 0.6.0`, `host_api ^1.4`
- `permissions`: `host.events`, `host.workbench`, `host.connections:read`, `host.data:read`, `host.schema:read`, `host.storage`, `host.observe:queries`, `host.ai`
- `contributions`:
  - `workbench`: `io.ngods.dbsync.workbench`
  - `command`: `io.ngods.dbsync.open`
  - `menus`: `commandPalette` & `appSidebar` (**wajib** `group: "navigation"` sesuai host word list DBX)
  - `context-menu`: `connection`, `table`, `routine` (declarative `open-workbench`)

---

## 3. Protokol RPC Go Sidecar (`backend/main.go`)

| Method | Fungsi |
| :--- | :--- |
| `dbsync/ping` | Cek kesehatan sidecar, versi, `dataDir`, jumlah workspace |
| `dbsync/workspaces/list` / `save` / `delete` | CRUD mapping lokal di `DBX_PLUGIN_DATA_DIR/workspaces.json` (otomatis strip kutip path, auto-hydrate dari `.dbsync.lock` saat state kosong, clear `driftCache` saat delete) |
| `dbsync/config/get` / `save` | Baca/tulis `<repo>/.dbsync.json` atomik (+ return `lockSummary` saat `get`) |
| `dbsync/state/summary` | Kembalikan `lastSyncedMs`, `objectCount`, serta status `lockEnabled`/`lockExists`/`lockObjectCount`/`hydrated` (auto-hydrate bila state kosong) |
| `dbsync/lockfile/export` | Tulis seluruh tracked objects dari state lokal ke `<repo>/.dbsync.lock` secara atomik (untuk repo eksisting / commit via CLI) |
| `dbsync/plan/discovery` | Query daftar database (PG) & schema |
| `dbsync/plan/fingerprints` | Query `ALL_OBJECTS.LAST_DDL_TIME` (Oracle) / per-type MD5 hashes (PG) |
| `dbsync/fp/begin` / `push` / `diff` | Stream chunk `<=180 KB` fingerprint server-side, hitung delta & catat `seenBuf` |
| `dbsync/plan/catalog` | Query catalog batched PG / `ALL_*` + `ALL_SOURCE` Oracle (tanpa `DBMS_METADATA`) |
| `dbsync/plan/targeted` | Query single-object (`table`, `view`, `index`, `trigger`, `routine`, `sequence`, `type`) untuk event DDL realtime |
| `dbsync/plan/verifyDrop` / `apply/dropIfMissing` | Verifikasi keberadaan 1 objek (`SELECT 1 ...`) dan hapus file lokal instan saat `DROP` |
| `dbsync/observation/parse` | Parse event `onHostEvent` UI dengan Go DDL parser, dedup `obs.ID`, & `resolveDefaultSchema` |
| `dbsync/apply/begin` / `finalize` | Buka/tutup sesi rekonsiliasi & jalankan Safe Delete Guard (+ Mass-Delete Sanity Guard) + flush state 1× |
| `dbsync/tables/begin` / `push` / `flush` | Stream chunk `<=180 KB` untuk kolom/constraint/comment PG & Oracle lalu rakit & tulis paralel |
| `dbsync/stream/begin` / `push` / `flush` | Stream chunk `<=180 KB` untuk step multi-baris per objek (`ora_all_source`, `ora_indexes`) agar objek besar (package body/procedure/index multi-kolom) tidak terbelah di batas chunk |
| `dbsync/apply/snapshot` | Parse, normalisasi, hash SHA-256, stamp fingerprint dari `fpBuf`, tulis paralel file berubah saja |
| `dbsync/fuzzy/search` / `content` | Fuzzy search in-memory multi-token + parallel scan isi `.sql` |
| `dbsync/git/status` / `diff` / `stage` / `unstage` / `discard` / `discardExternal` / `commit` / `push` / `pull` / `fetch` / `branches` / `checkout` / `init` / `clone` / `remotes` / `remote/set` / `remote/remove` | Operasi Git via system `git` CLI + Changeset Attribution (`My Changeset` vs `External DB Updates` + `EXT+` + `Conflict`) + `Branch-Env Guard` + commit-synced `.dbsync.lock` + smart-merge lockfile di `status` + fast `Push()` + timeout repo besar (`120s`–`180s`) |
| `dbsync/deploy/drift` | Deteksi drift arah balik (lokal Git vs state DB) paralel 8-worker: `modified`, `added`, `deleted` |
| `dbsync/deploy/preview` | Generate script migrasi SQL terurut dependensi (`CREATE OR REPLACE`, diff kolom `ALTER TABLE` vs `git HEAD`, terminator `/` Oracle, `BEGIN/COMMIT` PG, safe commented `DROP` default, Branch-Env Guard) |
| `dbsync/deploy/export` | Simpan script migrasi ke `<repo>/migrations/<YYYYMMDD_HHMMSS>_<slug>.sql` secara atomik |
| `dbsync/file/read` | Baca file `.sql` relatif yang aman (cap 512 KiB) untuk preview Fuzzy Finder |
| `dbsync/creds/set` / `status` / `delete` | OS Keyring cross-platform (Windows `advapi32.dll`, macOS Keychain `security -i`, Linux `secret-tool` stdin), tidak pernah mengembalikan secret |
| `host/observation` / `host/observation_gap` | Notifikasi dari DBX host; deteksi DDL async via debouncer 400ms |

---

## 4. Schema Konfigurasi `.dbsync.json`

```json
{
  "version": 1,
  "dialect": "postgres",
  "baseDir": "",
  "databases": ["oti", "mcgdata"],
  "databaseSchemas": {
    "mcgdata": ["mcgdata"],
    "oti": ["oti"]
  },
  "schemas": {
    "include": [],
    "exclude": ["pg_catalog", "information_schema", "pg_toast", "pg_temp_*", "pg_toast_temp_*"]
  },
  "objects": {
    "types": ["tables", "views", "materialized_views", "indexes", "triggers", "procedures", "functions", "packages", "package_bodies", "sequences", "types"],
    "includePatterns": [],
    "excludePatterns": [],
    "includeImplicitIndexes": false
  },
  "normalization": {
    "stripTablespace": true,
    "stripStorage": true,
    "stripOwner": true,
    "lineEnding": "lf"
  },
  "branchGuards": {
    "dev": { "blockedBranches": ["main", "master", "prod", "production"] },
    "staging": { "blockedBranches": ["prod", "production"] }
  },
  "lockfile": true
}
```

- `databaseSchemas[db]` meng-override `schemas.include` untuk database tersebut sehingga dua DB dengan nama schema sama (misal `public` atau `ora_fdw_oti`) dapat dipilih secara independen dan disimpan ke `<db>/<schema>/...` tanpa tabrakan.
- `lockfile` default `true` (bila field dihilangkan tetap dianggap aktif); lihat panduan tim di [TEAM_GUIDE.md](file:///D:/ngods/dbsync-dbx/docs/TEAM_GUIDE.md).

---

## 5. Strategi Performa (Teruji pada 29.637 Objek / 50.000+ Kolom)

1. **Byte-size-aware chunking (`MAX_CHUNK_BYTES = 180_000`)** — menjaga semua request bridge UI ↔ sidecar tetap jauh di bawah limit DBX (`Plugin bridge request is too large` & `8 MiB stdio-jsonl`).
2. **Streaming Table Buffer** — `pg_columns`, `pg_constraints`, `pg_table_comments` di-buffer per chunk di Go sidecar sebelum dirakit menjadi `CREATE TABLE` DDL.
3. **Auto-pagination cursor offset aktual (`offset += rows.length`, `MAX_PAGES = 200`)** — aktif otomatis saat `truncated === true` atau `rows.length >= pageSize`; tidak pernah meloncati baris ketika DBX memotong response berdasarkan ukuran byte (mis. `pg_routines` di-cap di `977` baris).
4. **Query optimasi PG** — `pg_types` memakai `LEFT JOIN` aggregate (bukan correlated subquery); `pg_indexes` memakai `LEFT JOIN pg_constraint`; **`pg_routines` memakai `MaxRows: 500` + `LIMIT` di page 1 + `pg_get_functiondef(s.oid)` tertunda di outer SELECT + tiebreaker `p.oid`**; **chunked selective `changedRefs` (batch `200`, threshold full catalog `> 2000`)** agar delta ratusan tabel (mis. `865` di `oti`) tidak memicu full dump `200k+` kolom.
5. **Oracle incremental** — `ALL_OBJECTS.LAST_DDL_TIME` fingerprinting sebelum fetch + bulk `ALL_SOURCE` (hindari N+1 `DBMS_METADATA.GET_DDL()`).
6. **Parallel file writer (8 goroutines)** + cache `os.MkdirAll` + skip tulis jika hash SHA-256 cocok.
7. **In-memory state cache (`state.Store.cache`)** — state `14.5 MB` (29.637 objek) tidak di-parse ulang dari disk di setiap chunk.
8. **UI anti-lag** — lazy `git diff`, virtual scrolling penuh di `CHANGES`/`STAGED` & `FuzzyFinder`, optimistic stage/unstage queue, byte-chunked Git RPC (`<=150 KB`), dan fuzzy search in-memory (~20ms pada 10k item).
9. **O(1) Git-accelerated attribution & drift** — `GitBlobSHA1` di `ExternalEntry` dan `TrackedObject` dibanding langsung via `git ls-files --stage -z` (~440ms untuk 38k file) + cache `DriftReport` di memori sidecar (`deploy/preview` `<50ms`).

---

## 6. Status Fase & Roadmap

### Selesai (`v0.1.0` → `v0.1.29`)
- [x] **Fase 0:** Verifikasi Host API DBX `0.6.83-beta`, `@dbx-app/plugin-cli v0.1.11`, Go `1.27.5`, validasi schema `manifest.json`, scaffold Go + Svelte 5.
- [x] **Fase 1:** Core Go engine (`config`, `ddl`, `state`, `fuzzy`, `sync`, `creds`), unit test 6/6 package PASS.
- [x] **Fase 2:** Git CLI service + Svelte 5 Workbench UI (Source Control, Branch Switcher, Manage Remote, Diff Viewer, Fuzzy Finder, Settings Modal, Confirm Dialog, Verbose Sync Log Drawer).
- [x] **Fase 3 (Windows lokal — PostgreSQL & Oracle 11g):**
  - **PostgreSQL enterprise** (`mcgdata` + `oti` = **29.637 objek**): per-type MD5 delta fingerprinting (`pg_types` `4.499ms -> 114ms`), dual-listener `● Live` realtime auto-sync, commit & push ke Gitea.
  - **Oracle 11g enterprise** (`MCGDATA` = **16.756 objek**): `ALL_USERS` tanpa `ORACLE_MAINTAINED`, `ROWNUM` pagination, direct `ALL_*` queries tanpa `DBMS_METADATA` (`ORA-31603`), `SYS_C%` & mview container filter di `ora_fingerprints`, realtime auto-sync **`65 ms`**, commit & push ke Gitea.
- [x] **Fase 4 — 2-Way Drift Detection & Deploy Preview (`v0.1.16`):**
  - Package Go baru `backend/internal/deploy` (`drift.go`, `preview.go`, `deploy_test.go`) + helper `git.Service.ShowFileAtHEAD`.
  - RPC `dbsync/deploy/drift`, `dbsync/deploy/preview`, `dbsync/deploy/export`.
  - UI `src/lib/DeployModal.svelte` + tombol **`↑ Deploy`** di header bar: deteksi `modified`/`added`/`deleted`, filter & seleksi per-objek, toggle `Include destructive DROP` (default OFF), toggle `BEGIN; … COMMIT;` (PG), Branch-Env Guard banner, Copy SQL, Export `migrations/*.sql`, dan **Verify / Re-sync DB**.
  - **Catatan Arsitektur Penting:** DBX Host API (`host.data:read`) bersifat **strictly read-only** (tidak ada `host.data:write` / `executeSql` pada `host_api ^1.4`). Oleh karena itu eksekusi DDL dilakukan aman oleh user di **DBX SQL Editor**, dan `● Live` watcher otomatis merekonsiliasi kembali ke Git.
- [x] **Distribusi Cross-Platform & `dbx-store` (`v0.1.16`):**
  - OS Keyring cross-platform (`keyring_windows.go`, `keyring_darwin.go` via `security -i`, `keyring_linux.go` via `secret-tool` stdin, fallback `keyring_other.go` untuk platform lain) + `keyring_test.go`.
  - `.github/workflows/ci.yml` (test matrix Ubuntu/Windows/macOS + cross-compile `windows/amd64`, `linux/amd64`, `darwin/amd64`, `darwin/arm64` + `svelte-check`/`vite build`).
  - `.github/workflows/plugin-release.yml` menggunakan reusable workflow resmi `t8y2/dbx/.github/workflows/plugin-release-reusable.yml@plugin-cli-v0.1.11` (menghasilkan unsigned `.dbxp` & `.artifact.json`; signing Ed25519 resmi dilakukan oleh CI `t8y2/dbx-store` setelah review).
  - `.dbx-store.json` diperbarui dengan `releaseNotes` `v0.1.29`, `tags`, serta lokalisasi `id-ID` dan `zh-CN`.
- [x] Riwayat perbaikan utama:
  - `v0.1.0`–`v0.1.5`: `menus.group = "navigation"`, multi-DB `databaseSchemas`, Verbose Sync Log Drawer, chunked apply `<=180 KB`, streaming table buffer, auto-pagination, in-memory state cache, BOM auto-strip.
  - `v0.1.6`: `skipStateSave` selama chunk streaming (flush 1× di `finalize`), UI & backend **Manage Git Remote (`origin`)**, `Push (-u)`, realtime logging.
  - `v0.1.7`: Fix `pg_types` (`relkind = 'c'`), compact state JSON, **server-side per-type PG MD5 fingerprinting**, streaming `dbsync/fp/*`, targeted `table`/`index`/`sequence`/`type` & verified `DROP`, dual-listener `onHostEvent` + `realtimeQueue` + badge `● Live`.
  - `v0.1.8`: Fix plural canonical `ObjectType` pada `pg_fp_*` + `normalizePGObjectType`, **Mass-Delete Sanity Guard**, `resolveDefaultSchema` untuk DDL tanpa prefix schema.
  - `v0.1.9`: Fix popup modal tertutup saat drag-select / copy-paste (`SettingsModal` non-backdrop close, `backdropMouseDown` guard di `ConfirmDialog` & `FuzzyFinder`).
  - `v0.1.10`: Fix Oracle 11g `ALL_USERS` (hapus `ORACLE_MAINTAINED`), paginasi Oracle `ROWNUM`, `verifyDrop` Oracle, fallback batched catalog `>200` objek.
  - `v0.1.11`: Ganti `DBMS_METADATA.GET_DDL` dengan query `ALL_*` langsung (`ora_columns`, `ora_constraints`, `ora_table_comments`, `ora_views`, `ora_matviews`, `ora_indexes`, `ora_sequences`).
  - `v0.1.12`: Fallback single `databaseSchemas` entry saat `obs.Database` kosong (Oracle), naikkan timeout Git (`120s`–`180s`) & log error Git ke Logs drawer.
  - `v0.1.13`: Filter `SYS_C%%` & container table `ALL_MVIEWS` pada `ora_fingerprints`, log `"Queued DDL while sync is running"`.
  - `v0.1.14`: Normalisasi `obs.Database` Oracle ke `ws.DefaultDatabase` (cegah duplikat key `mcgpri` vs `mcgdata`).
  - `v0.1.15`: **Virtual scrolling** penuh di `CHANGES`/`STAGED` (`App.svelte`) & `FuzzyFinder.svelte`, spinner + `gitBusyLabel` progress bar untuk operasi Git repo besar, pembersihan duplikat lokal & stale `mcgpri.*`, update dokumentasi & `git init` source plugin.
  - `v0.1.16`: **Fase 4 Deploy Drift & Preview** (`internal/deploy`, `DeployModal.svelte`), **cross-platform OS keyring** (macOS/Linux/Windows), **CI matrix & `dbx-store` metadata**.
  - `v0.1.17`: **Changeset Attribution (`My Changeset` vs `External DB Updates`)**: penyimpanan atribusi lokal terpisah di `DBX_PLUGIN_DATA_DIR/attribution/<ws>.json` (tidak pernah di-commit & tidak membebani state JSON besar), proteksi konflik saat `Sync Now` (tidak menimpa file `My Changeset`, badge `CONFLICT` + alasan `modified_in_both`/`added_in_both`/`dropped_in_db`), deteksi `EXT+` (`mine_on_external`) termasuk pemisahan index vs working tree saat sudah ter-stage, `Stage All` eksklusif `My Changeset`, peringatan commit jika file External ter-stage (kecuali initial bootstrap tanpa `HEAD`), `Discard External` & `Discard External & Pull` dengan invalidasi fingerprint state lokal, serta batching path Git per `100` file untuk Windows.
  - `v0.1.18`: **Fix Sync Now 585s (`pg_routines` & `oti · pg_columns` pagination bug)**: ganti `offset = (page - 1) * PAGE_SIZE` menjadi cursor aktual `offset += rows.length` (mencegah ribuan baris terlewati saat DBX memotong hasil berdasarkan byte size), naikkan `MAX_PAGES` `40 -> 200` (`1.000.000` baris kolom / `100.000` routine), batasi `pg_routines` ke `MaxRows: 500` dengan `LIMIT` page 1 + subquery deferred `pg_get_functiondef(s.oid)` + tiebreaker `p.oid`, serta chunk selective `changedRefs` per `200` objek (threshold full-catalog `200 -> 2000`) + flush tabel per triplet (`columns -> constraints -> comments`).
  - `v0.1.19`: **Fix tabrakan nama file overloaded PG (`EXT+` palsu di `MY CHANGESET`)**: tambahkan suffix hash SHA-256 8-char saat signature `> 64` karakter (`strings.TrimRight(s[:55], "_") + "_" + hash8`) di `ddl/mapper.go`, deteksi overload lintas chunk (`st.Objects` + `fpBuf`) di `sync/engine.go`, dan hanya tandai `Deleted: true` di `attr.External` saat file lama yang di-rename benar-benar berhasil dihapus dari disk.
  - `v0.1.20`: **Git terminal-speed (`Stage`/`Unstage`/`Discard`/`annotateGitStatus`)**: ganti loop batch `100` path (`86` proses `git add` -> timeout `120s`) dengan **1 proses tunggal** `--pathspec-from-file=- --pathspec-file-nul` via `stdin` (1× tulis `.git/index`, bebas limit command-line Windows), ganti loop `git show :path` di `annotateGitStatus` dengan **1 proses `git cat-file --batch`** streaming + 8-worker parallel disk hash untuk unstaged external, dan shortcut `git add -A` di UI saat semua unstaged berada di 1 grup yang sama.
  - `v0.1.21`: **Fix `refreshGitStatus()` timeout 60s pada `8.505` file staged (`cat-file --batch` `126s` → `ls-files --stage -z` `0,44s`!)**: simpan `GitBlobSHA1` di `ExternalEntry` saat `Sync Now` menulis file (`ddl.GitBlobSHA1`), ganti pengecekan utama staged attribution menjadi O(1) compare `git ls-files --stage -z` (`439 ms` untuk 38.163 file!), backfill `GitBlobSHA1` otomatis untuk legacy entries via 8-worker parallel working-tree check, dan catat error `git:status` ke Verbose Sync Log Drawer.
  - `v0.1.22`: **Fix `git commit` timeout 120s pada repo besar (`gc.auto` pipe hang Windows)**: commit `8.505` file sebenarnya selesai `< 1s`, tetapi memicu `git gc --auto` (threshold `6.700` loose objects) sehingga child process mewarisi pipe stdout/stderr dan menggantung hingga timeout DBX `120s`. Gunakan `-c gc.auto=0 commit -q` + `rev-parse --short HEAD` (juga `-c gc.auto=0` di `pull`/`fetch`), gunakan `CurrentBranch` (`rev-parse --abbrev-ref HEAD`) untuk Branch-Env Guard sebelum commit/push, dan panggil `refreshGitStatus()` otomatis saat `handleCommit` error.
  - `v0.1.23`: **Major UX & Speed Overhaul (Anti-Slop, Sat-Set, Anti-Lemot)**:
    - **Design System & Visual (`theme.css`, `Icon.svelte`, `sqlHighlight.ts`, `pathUtils.ts`):** Theme-aware Light & Dark DBX tokens, 100% SVG icons seragam (buang emoji/unicode soup), header 1 baris tenang tanpa wrap, inline progress bar tipis (Log Drawer jadi opt-in, tidak lagi auto-popup saat Sync Now), floating toast non-shifting.
    - **Source Control Sat-Set (`App.svelte`):** Resizable split pane (persisted), daftar file **nama-objek dulu** + toggle **Flat / Grouped (per schema·type)** dengan stage/unstage per grup, auto-collapse `EXTERNAL DB` (>20 file) dengan quick actions di header, **Optimistic Stage/Unstage queue** (`<1ms` tanpa lock UI + debounced reconcile), **Keyboard-first** (`↑↓`/`j`/`k`, `Space`/`s`, `/`, `r`, `Ctrl+Enter`/`Ctrl+Shift+Enter`) & **Multi-select** (`Shift`/`Ctrl`+Click), serta in-memory workspace status cache (pindah workspace 0ms).
    - **DiffViewer & Modals:** `DiffViewer.svelte` virtualized 60fps + SQL syntax highlighting + toggle **Unified / Side-by-Side** + Prev/Next hunk + Copy/Stage/Discard di header; `FuzzyFinder.svelte` command palette dengan filter chip tipe objek (`typeCounts` backend) + request seq guard + live SQL preview pane (`Ctrl+C` copy); `DeployModal.svelte` virtualized + highlighted SQL preview + auto-debounced generate; `SettingsModal.svelte` 3-tab rapi (`Repository & Git`, `DB Scope & Filters`, `Sync & Guards`).
    - **Backend & Sync Speed:** `git.Service.Status` dipangkas dari 4 proses serial → 2 paralel (`status` + `remote`, deteksi `IsRepo`/`HasHEAD` dari porcelain), `ReadIndexOIDsForPaths` scoped `ls-files --stage` (`<=60` path ~15ms vs ~440ms), async fuzzy index warm-up saat sidecar startup (`<10ms` cold-start), serta `Sync Now` skip `pg_databases` discovery + bounded concurrency 3 query PG paralel + pipelined sidecar writes.
  - `v0.1.24`: **Deploy Drift 100× Speedup & UX Overhaul (`66.4s` → `<1s` pada 38.170 objek)**:
    - **Fix root cause `deploy/preview` re-scan:** Cache `DriftReport` di memori sidecar (`plugin.driftCache`) sehingga generate preview & toggle checkbox tidak lagi memindai ulang 38k file (`<50ms`!), ganti `git.Status` dengan `CurrentBranch` (`~15ms`), dan batch `git cat-file --batch` (`ReadHEADBlobs`) untuk diff tabel vs `HEAD`.
    - **Git-accelerated O(1) Drift Scan:** Tambah `TrackedObject.GitBlobSHA1` (otomatis distamp saat `Sync Now` & auto-backfill 1× di background untuk state lama), `CaptureDriftSnapshot` paralel (`git status` + `git ls-files --stage -z`), skip `os.ReadFile` untuk file bersih yang OID-nya cocok, fast raw-hash skip sebelum regex `NormalizeDDL`, dan 16-worker disk read untuk kandidat berubah.
    - **`DeployModal.svelte` UX:** Group sesuai urutan eksekusi deploy (`1. Types & Sequences` → `7. Drops`) dengan checkbox per fase + toggle Flat, preset `All / Safe / None`, default safety `deleted` unchecked, pisahkan checkbox vs klik baris untuk auto-jump & highlight blok SQL (`PreviewSection.StartLine..EndLine`) + `Copy item SQL`, tab `Migration SQL | Item Diff`, badge warning per item, keyboard `↑↓`/`Space`, serta non-destructive rescan dengan cache reopen instan.
  - `v0.1.25`: **fzf-style Searchable Workspace Picker (`src/lib/WorkspacePicker.svelte`, `src/App.svelte`)**: ganti `<select>` bawaan di topbar dengan popover searchable multi-token fuzzy match (`name`, `dialect`, `environment`, `defaultDatabase`, `repoPath`), highlight `<mark>`, badge `PG`/`ORA` & env, path repo di baris kedua, navigasi keyboard (`↑↓`, `Ctrl+N`/`Ctrl+P`, `Enter`, `Esc`), dan click-outside close.
  - `v0.1.26`: Tambah shortcut global **`Ctrl+Shift+O`** untuk toggle `WorkspacePicker` (beserta hint di tooltip trigger).
  - `v0.1.27`: **Portable Team Lockfile (`.dbsync.lock`) & Git Large-Repo Reliability Fixes**: TSV terurut 1 baris/objek (`internal/state/lockfile.go`), aktif default (`lockfile: true`), commit-synced khusus file `.sql` yang di-stage, auto-hydrate & smart-merge setelah `git pull` (mempertahankan state lokal file dirty), tombol `Generate / Sync .dbsync.lock` di Settings + banner dismissible, fix bug onboarding `SettingsModal` New Workspace (auto-load `.dbsync.json` & deteksi `.dbsync.lock`), serta fix byte-chunking `bulkStage`/`bulkUnstage`/`discard`, split RPC `Commit & Push`, dan fast `Push()` tanpa full `git status`.
  - `v0.1.28`: **Guard `.dbsync.json` pada `SettingsModal`**: bandingkan snapshot canonical field team config + `blockedBranchesDirty` sebelum memanggil `dbsync/config/save`, sehingga perubahan lokal (nama workspace, koneksi DBX, polling, environment tag) tidak pernah menyentuh `.dbsync.json` atau menimpa `branchGuards[env]`.
  - `v0.1.29`: **Fix Oracle Incremental Sync Loop & Chunk Truncation**: pecah `ora_all_source` per `(OWNER, TYPE, NAME IN (...))` (`15` untuk `PACKAGE BODY`, `60` untuk tipe source lain) dan gunakan threshold per-tipe pada `OraclePlanner.BuildCatalogPlan` tanpa fallback full-catalog lintas tipe (cegah loop `MAX_PAGES=200` pada `ALL_SOURCE` >1 juta baris); tambah `dbsync/stream/begin|push|flush` di Go sidecar untuk `ora_all_source` & `ora_indexes` (cegah file `package_bodies`/`procedures` terpotong di batas chunk 180 KB); filter `NAME NOT LIKE 'BIN$%'` di `ora_all_source`; dan gabungkan Oracle `TYPE` + `TYPE BODY` ke 1 fingerprint (`BODY_FP`) & 1 file `types/<NAME>.sql`.
  - `v0.1.30` (belum rilis): **Keandalan sync & deploy**: konfirmasi untuk penghapusan massal dan semua penghapusan Oracle, rekonsiliasi drop Oracle, retry file gagal tulis + temp/rename, baseline deploy tabel dari snapshot DB, normalisasi storage/tablespace yang sadar konteks, `CHAR_LENGTH` Oracle, pengambilan ulang satu kali (`|r2`), perbaikan Discard pada `EXTERNAL DB`, nama file trigger PG `<tabel>__<trigger>.sql`, dan file terpisah untuk nama PG yang hanya beda huruf besar/kecil.

### Ditunda (Deferred) — Spesifikasi Desain Direct Driver Fallback
> **Status:** Sengaja **di-skip sementara** atas keputusan tim; arsitektur & helper OS keyring sudah disiapkan agar dapat ditambahkan kapan saja tanpa mengubah interface utama.

**Tujuan:** Mengaktifkan **background polling saat tab plugin DB Git Sync tertutup** (atau opsional direct SQL execution di luar batasan `host.data:read` DBX Host API) tanpa menyimpan password plaintext di disk.

**Rencana Implementasi saat Diaktifkan:**
1. **Dependency (Go):**
   - PostgreSQL: `github.com/jackc/pgx/v5`
   - Oracle 11g+: `github.com/sijms/go-ora/v2` (pure Go, tanpa CGO / Oracle Instant Client!)
2. **Abstraksi Driver (`backend/internal/sync/driver.go`):**
   - Reuse kontrak `QueryStep` & `QueryResult` yang sudah ada di `adapter.go`.
   - Interface `QueryExecutor` (`ExecReadOnly(ctx, step) (QueryResult, error)`), diimplementasikan untuk `pgx` dan `go-ora`.
   - Gunakan kembali seluruh `PostgresPlanner` & `OraclePlanner` (0 duplikasi SQL catalog!).
3. **Kredensial Aman (`backend/internal/creds` — SUDAH SIAP Cross-Platform):**
   - Windows: Credential Manager (`advapi32.dll` `CredWriteW`/`CredReadW`/`CredDeleteW`)
   - macOS: Keychain (`security -i`, secret via stdin)
   - Linux: Secret Service (`secret-tool`, secret via stdin)
   - DSN hanya disimpan di OS keyring dengan key `io.ngods.dbsync/<workspaceId>`, tidak pernah dikembalikan ke UI atau di-commit ke Git.
4. **Konfigurasi Workspace (`useDirectConn` — field sudah ada di `WorkspaceMapping`):**
   - Default tetap `false` (pakai DBX Host API `host.data:read`).
   - UI `SettingsModal` dapat menambah form opt-in DSN + tombol Test Connection ketika fitur ini diaktifkan.
5. **Trade-off yang Perlu Dipertimbangkan:**
   - Menambah ukuran binary sidecar (estimasi +4–8 MB per target OS).
   - Menambah tanggung jawab keamanan (plugin mengelola koneksi jaringan & TLS sendiri, di luar izin consent Host API DBX).
   - Untuk eksekusi `2-Way Deploy`, tetap wajib konfirmasi in-page eksplisit + Branch-Env Guard.

### Roadmap Berikutnya (Opsional)
1. **Rilis Publik ke `t8y2/dbx-store`:** Publish tag GitHub Release `v0.1.28` → workflow menghasilkan unsigned `.dbxp` + `release-candidates.json` → ajukan 1 PR kandidat ke `t8y2/dbx-store:main`.
2. **Direct Driver Fallback (Deferred):** Implementasikan spesifikasi di atas bila background polling saat tab tertutup dibutuhkan.
3. **Peningkatan Diff Struktural Tabel Fase 4:** Deteksi rename kolom/constraint/index otomatis dan diff `ALTER SEQUENCE` / `ALTER TABLE` constraint.
