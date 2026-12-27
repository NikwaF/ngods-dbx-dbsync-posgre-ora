# Session Handoff — `dbsync-dbx` (`io.ngods.dbsync`)

Dokumen ringkas untuk melanjutkan pengembangan di sesi baru tanpa kehilangan konteks. Baca [PLAN.md](file:///D:/ngods/dbsync-dbx/docs/PLAN.md) untuk detail arsitektur & roadmap lengkap, dan [TEAM_GUIDE.md](file:///D:/ngods/dbsync-dbx/docs/TEAM_GUIDE.md) untuk panduan onboarding tim (`.dbsync.lock`).

---

## 1. Status Saat Ini (`v0.1.30`, belum di-commit dan belum rilis)

- **Workspace:** `D:\ngods\dbsync-dbx`
- **Plugin terakhir ter-package:** `dist\io.ngods.dbsync-0.1.30-windows-x64.dbxp` (unsigned review candidate)
- **Baru di `v0.1.30` (keandalan sync & deploy, prioritas 1 dari [review v0.1.29](handoff-v0.1.30/HANDOFF.md)):**
  - **Penghapusan perlu konfirmasi** (`delete_guard.go`, RPC `dbsync/apply/confirmDeletes`): semua objek hilang, lebih dari 10% (minimal 5), atau penghapusan apa pun di Oracle (`ALL_OBJECTS` juga menyembunyikan objek saat grant dicabut). Polling dan realtime hanya memberi peringatan.
  - **Drop Oracle oleh orang lain kini terdeteksi** (`api.ts` meneruskan `complete` untuk kedua dialek), selalu lewat konfirmasi di atas.
  - **File gagal tulis dicoba lagi** (`files.go`): state hanya diperbarui untuk file yang benar-benar tertulis; menimpa file lama memakai temp + rename. Tidak ada lock yang ditahan saat menulis file.
  - **Deploy tabel dibandingkan dengan snapshot DB terakhir** (`GitBlobSHA1` + `git cat-file --batch`), bukan HEAD. Bila blob tidak ada di Git: fallback ke HEAD dengan peringatan.
  - **Normalisasi tidak lagi merusak DDL** (`physical.go`): klausa storage/tablespace hanya dibuang di tempat klausa itu bisa muncul. Panjang `VARCHAR2(n CHAR)` Oracle memakai `CHAR_LENGTH`.
  - **Pengambilan ulang satu kali** (`fingerprint_rev.go`): fingerprint objek yang terdampak diberi akhiran `|r2`.
  - **Discard tidak lagi membuat file tertinggal** (`discard.go`): isi file setelah discard menjadi baseline baru dengan fingerprint kosong, jadi `Sync Now` menulis versi DB lagi tanpa konflik palsu dan Deploy tidak menawarkan versi lama. Pengecualian: discard yang kembali ke edit lokal yang sudah di-stage tidak mengubah baseline. Objek yang sudah di-drop dilacak lagi (`ExternalEntry.Ref`) agar Deploy tidak menawarkan membuatnya ulang. `ReconcilePulled` menangani `Discard & Pull` di repo tanpa `.dbsync.lock`.
  - **File trigger PG bernama `<tabel>__<trigger>.sql`**: nama tabel disimpan di `ObjectRef.Signature`, jadi format lock tidak berubah. Penggantian nama satu kali ada di `rename.go`: diproses sebelum `holdDeletes`, dan file dengan edit lokal tetap disimpan (konflik `renamed_file`). `DROP TRIGGER … ON <tabel>` di Deploy kini lengkap.
  - **Nama PG yang hanya beda huruf besar/kecil** (`ddl/clash.go`): yang memuat huruf besar mendapat akhiran `~<6 hex>`, hanya bila benar-benar bentrok.
- **Sebelumnya di `v0.1.29` (Fix Oracle Incremental Sync Loop, Chunk Truncation, `BIN$%`, & `TYPE BODY`):**
  - **Root cause terukur di Oracle `MCGDATA` (`2.091.495` baris `ALL_SOURCE`):** `ora_all_source` 1-query terpotong di `MAX_PAGES = 200` di tengah `PROCEDURE` (`3.907`/`6.836` proc, `0` trigger, `0` type → `3.735` objek hilang) sehingga tiap `Sync Now` melampaui threshold `> 2000` dan fallback full sync terus-menerus; selain itu `applyPayloadChunked` 180 KB membelah `ora_all_source` di tengah object sehingga `49` package body & `483` procedure tertimpa hanya separuh belakangnya.
  - **Fix (`oracle.go`, `engine.go`, `main.go`, `api.ts`):**
    - Oracle tidak lagi fallback `useFull = true` di `dbsync/fp/diff` — `OraclePlanner.BuildCatalogPlan` mem-batch `ALL_SOURCE` per `(OWNER, TYPE, NAME IN (...))` (`15` untuk `PACKAGE BODY`, `60` untuk tipe lain) dan menentukan selective vs full-schema secara independen per tipe metadata (`oraTableFullThreshold = 1000`, `oraMetadataFullThreshold = 500`).
    - Tambah `dbsync/stream/begin|push|flush` (`streamBuf` di `Engine`) dan arahkan `ora_all_source` + `ora_indexes` (`MULTI_ROW_OBJECT_STEPS`, termasuk di `runTargetedSync`) ke streaming buffer sehingga objek besar tidak pernah terbelah di batas chunk 180 KB.
    - Tambah filter `AND NAME NOT LIKE 'BIN$%'` di `ora_all_source`.
    - Gabungkan Oracle `TYPE` + `TYPE BODY` menjadi 1 fingerprint (`BODY_FP` scalar subquery pada baris `TYPE`) dan 1 file `types/<NAME>.sql`.
    - Regression test baru: `TestOracleSelectiveBatchingTypeBodyAndStreamBuffer`.
- **Sebelumnya di `v0.1.28`:** `SettingsModal.svelte` hanya menulis `.dbsync.json` saat field team config benar-benar berubah (snapshot comparison + guard `blockedBranchesDirty`), sehingga ubah nama workspace / koneksi DBX / polling / environment tag tidak pernah mengotori `.dbsync.json` atau menimpa `branchGuards[env]`.
- **Sebelumnya di `v0.1.27` (Shared `.dbsync.lock` Skip Initial Sync + Fix Git Stage/Commit/Push Repo Besar):**
  - **Portable Team Lockfile (`.dbsync.lock`):** Format TSV terurut 1 baris/objek (`backend/internal/state/lockfile.go`) tanpa `connectionId`/`workspaceId`/path lokal, aktif default (`"lockfile": true` di `.dbsync.json`), commit-synced otomatis saat Commit di plugin (hanya update entry file `.sql` yang di-stage), auto-hydrate saat dev baru clone (**0 initial sync** → Fuzzy Finder, Deploy Drift, & delta `Sync Now` langsung aktif), dan smart-merge saat `.dbsync.lock` berubah setelah `git pull`/checkout (mempertahankan state lokal file dirty/uncommitted).
  - **UI & Onboarding Fix:** Tombol `Generate / Sync .dbsync.lock` di `SettingsModal` + banner tipis opsional (dismissible) jika repo punya state lokal tapi belum punya `.dbsync.lock`, badge `LOCK`/`CFG` di `pathUtils.ts`, dan fix bug `SettingsModal` New Workspace agar auto-load `.dbsync.json` + deteksi `.dbsync.lock` saat path repo diisi (mencegah `.dbsync.json` tim ketimpa kosong).
  - **Fix 3 Bug Git Repo Besar:** Byte-chunking `<=150 KB` di `bulkStage`/`bulkUnstage`/`confirmDiscardBatch` + timeout `discard` 120s (`chunkPathsByBytes`), pisah `Commit & Push` menjadi 2 RPC berurutan (`commit` → `push`), dan optimasi `git.Service.Push()` memakai `CurrentBranch` + cek `@{u}` (~20ms, tidak lagi memanggil full `git status -uall` 30s).
- **Sebelumnya di `v0.1.26`:** Shortcut global **`Ctrl+Shift+O`** untuk toggle `WorkspacePicker` (plus hint di tooltip trigger).
- **Sebelumnya di `v0.1.25` (fzf-style Searchable Workspace Picker):**
  - `src/lib/WorkspacePicker.svelte`: menggantikan `<select>` native di topbar dengan dropdown searchable bergaya fzf (multi-token subsequence fuzzy match di `name`, `dialect`, `environment`, `defaultDatabase`, `repoPath`, highlight `<mark>`, badge `PG`/`ORA` & env, path repo di baris kedua, keyboard-first `↑↓` / `Ctrl+N`/`Ctrl+P` / `Enter` / `Esc`, click-outside close).
  - `src/App.svelte`: integrasi `WorkspacePicker` + sinkronisasi `open` state dengan `Escape` dan branch popover.
- **Sebelumnya di `v0.1.24` (Deploy Drift 100× Speedup & UX Overhaul — `66,4s` → `<1s`):**
  - **Root cause terukur di repo nyata (`38.170` objek):** `DetectDrift` sebelumnya membaca + menjalankan regex `NormalizeDDL` ke seluruh 38.170 file (`66.465 ms`), dan `dbsync/deploy/preview` memanggil ulang `DetectDrift` penuh setiap kali generate preview atau toggle checkbox!
  - **Fix Performa (`drift.go`, `preview.go`, `service.go`, `store.go`, `engine.go`, `main.go`):**
    - Simpan `GitBlobSHA1` di `TrackedObject` (distamp otomatis saat `Sync Now` + auto-backfill 1× di background untuk state legacy).
    - `CaptureDriftSnapshot` menjalankan `git status` + `git ls-files --stage -z` paralel (~0,5s), sehingga `DetectDriftWithGit` memverifikasi file bersih secara O(1) di memori tanpa `os.ReadFile` / `WalkDir` (plus fast raw-hash skip & 16-worker untuk kandidat berubah).
    - Cache `DriftReport` di memori sidecar (`plugin.driftCache`) + `CurrentBranch` (~15ms) + `ReadHEADBlobs` (`git cat-file --batch`) → `deploy/preview` instan **`<50 ms`**.
  - **Fix UX (`DeployModal.svelte`):** Grouping urutan eksekusi deploy (`1. Types & Sequences` → `7. Drops`) dengan checkbox per fase + toggle Flat, quick-select `All / Safe / None`, default hanya centang `modified & added` (`deleted` off), klik baris auto-jump & highlight blok SQL + `Copy item SQL`, tab `Migration SQL | Item Diff`, badge warning per item, keyboard `↑↓`/`Space`, serta non-destructive rescan + cache reopen.
- **Sebelumnya di `v0.1.23` (Major UX & Speed Overhaul — Anti-Slop, Sat-Set, Anti-Lemot):**
  - **Visual & Layout:** `src/lib/theme.css` (adaptif Light & Dark DBX via `window.dbxPlugin.theme`), `src/lib/Icon.svelte` (SVG seragam 14–16px menggantikan semua emoji/unicode), header 1 baris padat, **resizable split pane** (persisted), **inline progress bar** (Log Drawer opt-in, tidak auto-buka), floating toast.
  - **Source Control Sat-Set (`src/App.svelte`, `src/lib/pathUtils.ts`):** Baris file **nama-objek dulu** + toggle **Flat / Grouped (per schema·type)** dengan stage/unstage per grup, auto-collapse `EXTERNAL DB` (>20 file) dengan aksi cepat di header, **Optimistic Stage/Unstage queue** (`<1ms` respons UI + debounced reconcile), **Keyboard-first** (`↑↓`/`j`/`k`, `Space`/`s`, `/`, `r`, `Ctrl+Enter`/`Ctrl+Shift+Enter`), **Multi-select** (`Shift`/`Ctrl`+Click), dan in-memory workspace cache (0ms switch).
  - **DiffViewer & Modals:** `DiffViewer.svelte` virtualized + SQL syntax highlighting (`sqlHighlight.ts`) + **Unified / Side-by-Side** + Prev/Next hunk + Stage/Discard/Copy di header; `FuzzyFinder.svelte` command palette dengan filter chip tipe objek (`typeCounts` backend) + anti-race seq guard + live SQL preview pane (`Ctrl+C` copy); `DeployModal.svelte` virtualized drift + highlighted SQL preview + auto-debounced generate; `SettingsModal.svelte` 3-tab rapi.
  - **Speed Backend & Sync (`service.go`, `fuzzy/index.go`, `main.go`, `api.ts`):** `git.Service.Status` dipangkas 4 proses serial → 2 paralel (`status` + `remote`), `ReadIndexOIDsForPaths` scoped `<=60` path (~15ms), async fuzzy index warm-up saat startup sidecar (`<10ms` cold start), `Sync Now` skip `pg_databases` + bounded concurrency 3 query PG + pipelined apply.
- **Sebelumnya di `v0.1.22` (Fix `git commit` Hang / Timeout 120s pada Commit Besar):**
  - **Root cause terkonfirmasi di repo nyata (`8.505` file / `8.537` loose objects):** `git commit` selesai membuat commit `3a0257ff` dalam **`< 1 detik`** (`15:37:37` → `15:37:38`), lalu memicu **`git gc --auto`** (melewati threshold default `6.700` loose objects) sehingga `exec.Command` Windows menggantung menunggu pipe stdout/stderr sampai timeout DBX `120s` (meninggalkan `.git/objects/dc/tmp_obj_P9TIjP`).
  - **Fix:**
    - `backend/internal/git/service.go`: `git -c gc.auto=0 commit -q -m <msg>` + `rev-parse --short HEAD` (juga `-c gc.auto=0` di `Pull`/`Fetch`), dan helper cepat `CurrentBranch`.
    - `backend/main.go`: Branch-Env Guard di `commit`/`push` memakai `CurrentBranch` (~20ms, tidak perlu full `git status` sebelum commit).
    - `src/App.svelte`: `handleCommit` selalu memanggil `refreshGitStatus()` di blok `catch` agar UI tidak pernah tertinggal saat commit sebenarnya berhasil atau push gagal.
- **Sebelumnya di `v0.1.21` (Fix `refreshGitStatus()` Freeze/Timeout pada 8.505 Staged Files):**
  - **Root cause terukur di repo nyata (`38.163` file):** `git cat-file --batch` pada `8.505` file staged makan **`126.029 ms`** (> timeout `60s` di `refreshGitStatus()`), sehingga UI membeku di tampilan lama (`7.700` + `805`) tanpa menulis error ke Logs drawer.
  - **Fix (`287×` lebih cepat — `439 ms` untuk seluruh `38.163` file!):**
    - `ddl.GitBlobSHA1` (`normalizer.go`) + `ExternalEntry.GitBlobSHA1` (`store.go`) distamp saat `Sync Now` menulis file.
    - `git.Service.ReadIndexOIDs` (`service.go`) memakai `git ls-files --stage -z` (**`439 ms`**, tanpa dekompresi blob `.git/objects`).
    - `annotateGitStatus` (`main.go`): O(1) compare `indexOIDs[path] == ext.GitBlobSHA1`, plus 8-worker parallel fallback + auto-backfill `GitBlobSHA1` untuk entry legacy yang tidak unstaged.
    - `src/App.svelte`: log error `git:status`, `ai:summarize`, `git:checkout` ke Verbose Sync Log Drawer.
- **Sebelumnya di `v0.1.20` (Git Terminal-Speed untuk Repo Besar):**
  - `backend/internal/git/service.go`: `Stage`, `Unstage`, dan `Discard` sekarang memakai **`--pathspec-from-file=- --pathspec-file-nul`** via `stdin` (1 proses `git`, 1× tulis `.git/index`, bebas timeout 86× `git add` & bebas limit command line Windows).
  - `ReadIndexBlobs`: 1 proses `git cat-file --batch` streaming (menggantikan `8.505× git show :path` di `annotateGitStatus`).
  - `backend/main.go`: `annotateGitStatus` memakai `ReadIndexBlobs` + 8-worker parallel `os.ReadFile` untuk hash file unstaged external.
  - `src/App.svelte`: shortcut `[]` (`git add -A`) saat semua file unstaged berada di 1 grup yang sama.
  - Test baru: `TestPathspecSingleProcessAndReadIndexBlobs` (`service_test.go`).
- **Sebelumnya di `v0.1.19` (Fix Overload Filename Collision & Fake `EXT+`):**
  - **Root cause terkonfirmasi di `mcgdata` + `oti` (`24` path tabrakan):**
    1. `17` path akibat `sanitizeSignature` memotong signature `> 64` char tanpa hash (mis. `excelgen$setbindvariable` 3 overload, `generate_otp_prop_hgjual2` 2 overload), sehingga overload ke-2 menimpa file overload ke-1 dan memicu false-positive `EXT+` di `MY CHANGESET`.
    2. `4` path akibat overload terpisah di chunk `180 KB` berbeda (`insert_acost_dc`, `tambahplu_efektif53`, `transfer_rak_cid_nonsewa`, `trf_listing_fee_igr`).
    3. `3` path karena case-insensitive NTFS Windows pada quoted PG identifier berbeda huruf besar/kecil (`seq_mkbpom_unggah`, `ms_dharga`, `results`).
  - **Fix yang diterapkan:**
    - `backend/internal/ddl/mapper.go`: saat `len(s) > 64`, gunakan `strings.TrimRight(s[:55], "_") + "_" + hex(sha256(s)[:4])` (tetap `<= 64` char, 0 tabrakan; signature pendek tidak berubah).
    - `backend/internal/sync/engine.go`: hitung distinct routine key per `(db, schema, type, name)` lintas chunk saat ini, `st.Objects`, dan `fpBuf`; dan hanya catat `Deleted: true` di `attr.External` jika `os.Remove(oldAbs) == nil`.
    - Regression tests: `TestRelativePath` (`ddl_test.go`) & `TestOverloadDetectionAcrossChunksAndLongSignatures` (`engine_test.go`).
- **Sebelumnya di `v0.1.18` (Fix `Sync Now` 585.254 ms → incremental ~20s):**
  - **Root cause terkonfirmasi dari log nyata (`172.31.93.221 mcgdata`):**
    1. `mcgdata · pg_routines` dipotong DBX berdasarkan byte size di `977` baris (`128s`), tetapi `runQueryStepPaginated` loncat ke `OFFSET 5000` sehingga **7.663** dari **9.497** routine terlewati (termasuk `delete_hgjual` tanpa fingerprint) → setiap `Sync Now` melihat `7.664` new/changed → fallback full catalog.
    2. `oti · pg_columns` berhenti di `MAX_PAGES = 40` (`200.000` baris, `TRUNCATED`), memotong **865** dari **6.656** tabel → setiap `Sync Now` melihat `865` new/changed → fallback full catalog.
  - **Fix yang diterapkan:**
    - `src/lib/api.ts`: cursor offset aktual `offset += next.payload.rows.length`, `LIMIT pageSize` di page 1 untuk PostgreSQL, `MAX_PAGES = 200`, dan flush streaming tabel per triplet (`columns -> constraints -> comments`).
    - `backend/internal/sync/postgres.go`: `pg_routines` memakai `MaxRows: 500`, deferred `pg_get_functiondef(s.oid)` di outer SELECT, serta tiebreaker `p.oid`; `buildSelectiveCatalogPlan` memecah `changedRefs` ke batch `200` (mendukung hingga `2.000` objek selektif).
    - `backend/main.go`: naikkan threshold `useFull` di `dbsync/fp/diff` dari `200` menjadi `2000`.
    - Test regresi `TestPostgresSelectiveBatchingAndRoutinesPageSize` di `backend/internal/sync/engine_test.go`.
- **Sebelumnya di `v0.1.17`:**
  - **Changeset Attribution (`My Changeset` vs `External DB Updates`):**
    - Metadata lokal per device di `DBX_PLUGIN_DATA_DIR/attribution/<workspaceId>.json` (di-cache di memori, tidak membebani `states/<ws>.json` dan tidak pernah di-commit ke Git).
    - `● Live` (`OriginRealtime`) masuk `My Changeset`; `Sync Now` / polling (`OriginExternal`) masuk `External DB Updates` (termasuk objek `DROP`).
    - **Conflict Guard:** `Sync Now` tidak menimpa/menghapus file yang sedang diedit lokal di `My Changeset` — menandai `CONFLICT` (`modified_in_both` / `added_in_both` / `dropped_in_db`) dan menjaga `Fingerprint`/`ContentHash` state sebelumnya.
    - **Edited on top of External (`EXT+`):** mengedit file External otomatis menaikkan file ke `My Changeset` dengan badge `EXT+` (jika versi External sudah ter-stage, entry `Staged` tetap berlabel `EXT` via `git show :path`).
    - **`Stage All`** hanya meng-stage `My Changeset`; **`Stage External`**, **`Discard`**, dan **`Discard & Pull`** (`dbsync/git/discardExternal`) khusus grup `External DB Updates` (otomatis meng-invalidate fingerprint state untuk file yang di-discard).
    - Konfirmasi peringatan sebelum commit jika ada file `EXT` ter-stage (dilewati saat initial bootstrap tanpa `HEAD`).
    - Batching `git add`/`reset`/`checkout` per `100` path untuk menghindari batas panjang command line Windows.
- **Sebelumnya di `v0.1.16`:**
  - **Fase 4 — 2-Way Drift Detection & Deploy Preview (`backend/internal/deploy`, `src/lib/DeployModal.svelte`):** deteksi drift lokal Git → DB (`modified`/`added`/`deleted`), `CREATE OR REPLACE` otomatis, column-level `ALTER TABLE` diff vs `git HEAD`, terminator `/` Oracle PL/SQL, safe commented `DROP` default, Branch-Env Guard, Export `migrations/*.sql`, dan Verify/Re-sync DB (jujur terhadap batasan `host.data:read` read-only).
  - **Cross-Platform OS Keyring (`backend/internal/creds`):** Windows (`advapi32.dll`), macOS Keychain (`security -i` stdin), Linux Secret Service (`secret-tool` stdin), fallback `keyring_other.go` + `keyring_test.go`.
  - **CI & `dbx-store` Metadata:** `.github/workflows/ci.yml` (test matrix + cross-compile 4 target OS/arch) & `.dbx-store.json` lengkap (`releaseNotes`, `tags`, `id-ID`, `zh-CN`).
- **Status uji nyata (diwarisi dari `v0.1.15`):**
  - **PostgreSQL enterprise (`mcgdata` + `oti`, 29.637 objek):** PASS — server-side per-type MD5 delta fingerprinting, `pg_types` `4.499ms -> 114ms`, `● Live` realtime auto-sync, compact state JSON, commit & push ke Gitea.
  - **Oracle 11g enterprise (`MCGDATA`, 16.756 objek):** PASS — `ALL_USERS` tanpa `ORACLE_MAINTAINED`, `ROWNUM` pagination, query `ALL_*` langsung tanpa `DBMS_METADATA.GET_DDL` (`ORA-31603`), `SYS_C%` & container table mview difilter di `ora_fingerprints`, realtime auto-sync **`65 ms`**, commit & push ke Gitea.

---

## 2. Environment & Toolchain Lokal (CRITICAL GOTCHAS)

| Tool | Lokasi / Versi | Catatan |
| :--- | :--- | :--- |
| **Go (pakai yang ini!)** | `C:\Users\USER\AppData\Local\Programs\go\bin\go.exe` (`go1.27.5`) | `C:\Program Files\Go\bin\go.exe` masih berisi **`go1.17.6`** dan bisa mendahului di system `PATH` shell non-interaktif! **Selalu prepend** `C:\Users\USER\AppData\Local\Programs\go\bin` ke `$env:Path` saat menjalankan `go` atau `dbx-plugin package`. |
| **Node / npm / pnpm** | `v24.18.0` / `11.16.0` / `12.29.0` | Siap (`dbx-plugin dev` butuh Node 22+). |
| **Git** | `2.35.3.windows.1` | Siap. |
| **DBX Desktop** | `C:\Users\USER\AppData\Local\DBX\dbx.exe` (`0.6.83-beta.20261216.1`) | Plugin data: `C:\Users\USER\AppData\Roaming\com.dbx.app\plugin-data\io.ngods.dbsync\` |
| **`@dbx-app/plugin-cli`** | `v0.1.11` (via `npx -y`) | Perintah `dbx-plugin create / dev / package / keygen`. |
| **Go SDK pin** | `github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk v0.0.0-20261222025657-9307b2a05608` | Tag `v0.1.0` bawaan template tidak ada di upstream `t8y2/dbx`! Sudah ter-cache di `D:\go\pkg\mod`. |

---

## 3. Data Uji Nyata Saat Ini

1. **PostgreSQL — `D:\ngods\db\pg-172.31.93.221-mcgdata`**
   - Workspace: `ws-1798022073804` (`postgres · prod`, `defaultDatabase: "mcgdata"`)
   - State: `states\ws-1798022073804.json` (~13,3 MB)
2. **PostgreSQL — `D:\ngods\db\pg-172.31.93.221-oti`**
   - Workspace: `ws-1798064719538` (`postgres · prod`, `defaultDatabase: "mcgdata"`)
   - State: `states\ws-1798064719538.json` (~7,2 MB)

*(Workspace lama `ws-1797911141493` `172.31.93.221_mcgdata` & `ws-1797919153541` `oracle-db168-mcgdata` sudah dihapus; hasil uji Oracle 11g 16.756 objek tetap tercatat di bagian 1 / `PLAN.md`.)*

---

## 4. Perintah Build, Test, dan Package (PowerShell 5.1)

```powershell
$env:Path = "C:\Users\USER\AppData\Local\Programs\go\bin;$env:Path"

# Frontend check & build
npm run check; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
npm run build; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

# Go tests
Push-Location "D:\ngods\dbsync-dbx\backend"; go test -v ./...; $t = $LASTEXITCODE; Pop-Location
if ($t -ne 0) { exit $t }

# Package Windows .dbxp -> dist/io.ngods.dbsync-<version>-windows-x64.dbxp
npx -y @dbx-app/plugin-cli package .

# Simpan HANYA rilisan .dbxp terbaru di Git (hapus yang lama dari tracking Git)
git rm -q dist/io.ngods.dbsync-<prev-version>-windows-x64.dbxp
git add -f dist/io.ngods.dbsync-<version>-windows-x64.dbxp
```

> Saat menaikkan versi, update **keduanya**: `manifest.json` (`"version"`) dan `backend/main.go` (`pluginVersion`), lalu pastikan **hanya `.dbxp` terbaru** yang di-track di `dist/`.

---

## 5. Gotchas / Pelajaran Penting dari Uji Nyata

1. **`menus.group` word list DBX:** JSON schema mengizinkan string bebas, tetapi runtime DBX hanya menerima `navigation`, `primary`, `secondary`, `destructive`.
2. **Sandbox iframe DBX:** `window.alert`/`confirm`/`prompt` diblok — selalu pakai `src/lib/ConfirmDialog.svelte`.
3. **Bridge size limit:** Kirim chunk `<=180 KB` untuk streaming `tables/*` dan `fp/*` serta `applyPayloadChunked`.
4. **Canonical `ObjectType` PLURAL:** `ddl.ObjectType` & `cfg.AllowsObjectType` memakai plural (`tables`, `views`, `functions`, `procedures`, dll.). Pada `v0.1.7`, query `pg_fp_*` sempat mengembalikan singular sehingga Safe Delete Guard menganggap semua file ter-drop. Sudah fixed di `v0.1.8` + `normalizePGObjectType` + **Mass-Delete Sanity Guard** (tolak hapus massal jika `prevInDB >= 20`, `len(seen) > 0`, dan `matchedInDB == 0`).
5. **Oracle 11g Compatibility:**
   - `ALL_USERS` tidak punya `ORACLE_MAINTAINED` (`ORA-00904`, baru ada di 12c+).
   - `DBMS_METADATA.GET_DDL` bisa gagal `ORA-31603` pada mview / tanpa `SELECT_CATALOG_ROLE` → pakai query `ALL_*` langsung (`ALL_TAB_COLUMNS`, `ALL_CONSTRAINTS`, `ALL_TAB_COMMENTS`, `ALL_VIEWS`, `ALL_MVIEWS`, `ALL_INDEXES`, `ALL_SEQUENCES`).
   - Paginasi Oracle pakai `ROWNUM` wrapper (jalan di 11g dan 12c+).
   - `ora_fingerprints` wajib menyaring `SYS_C%%` & container table `ALL_MVIEWS` agar konsisten dengan `BuildCatalogPlan` (kalau tidak, ribuan `SYS_C*` memicu full `ora_all_source` terus-menerus).
   - `obs.Database` dari DBX Oracle mengirim SID/service (`mcgpri`) yang bisa berbeda dari `ws.DefaultDatabase` (`mcgdata`) → normalisasi ke `ws.DefaultDatabase` untuk Oracle agar key state konsisten.
6. **PowerShell 5.1 JSON trap:** Jangan pakai `Set-Content -Encoding UTF8` (menambah BOM `\ufeff`). `store.go` dan `config.go` sudah auto-strip BOM, dan untuk edit JSON dari shell lebih aman pakai Node (`fs.writeFileSync`).
7. **Modal drag-select trap:** `SettingsModal.svelte` menonaktifkan penutupan via klik backdrop agar tidak tertutup saat drag-select / copy-paste; `ConfirmDialog` & `FuzzyFinder` memakai guard `backdropMouseDown`.
8. **Git timeouts & chunking untuk repo besar:** `bulkStage`/`bulkUnstage`/`discard` di-chunk `<=150 KB` per RPC (`chunkPathsByBytes`), `Stage`/`Unstage`/`Discard` timeout `120s` (UI `150s`/`120s`), `Commit & Push` dipisah jadi 2 RPC berurutan (`Commit` `120s`/UI `150s`, `Push` `180s`/UI `240s` via fast `CurrentBranch` + `@{u}`), dan semua error/output Git tercatat di Sync Log Drawer.
9. **Escaping `%` di Go `fmt.Sprintf`:** Di query SQL dengan `LIKE 'SYS_C%%'`, selalu gunakan `%%`.
10. **Byte-size truncation pagination trap (DBX `host.data:read`):** DBX bisa mengembalikan `< maxRows` (mis. `977` dari `5000` pada `pg_routines`) dengan `truncated: true`. **Jangan pernah** pakai `offset = (page - 1) * PAGE_SIZE` — selalu gunakan cursor aktual `offset += rows.length`, dan terapkan `LIMIT pageSize` di page 1 untuk query PG berbiaya tinggi seperti `pg_get_functiondef`.
11. **Overload filename collision trap:** Jangan memotong signature PG panjang tanpa suffix hash (bisa menimpa overload berbeda dan memicu false-positive `EXT+`), dan selalu hitung jumlah key unik routine lintas chunk (`st.Objects` + `fpBuf`).
12. **Large-repo Git index lock trap:** Jangan pernah loop `git add`/`reset`/`checkout` per batch `100` path atau loop `git show :path` per file di Windows NTFS (~38k file). Gunakan `--pathspec-from-file=- --pathspec-file-nul` (1 proses) untuk operasi index.
13. **`git cat-file --batch` vs `git ls-files --stage -z`:** Di Windows NTFS, membaca/mendekompresi `8.505` blob via `git cat-file --batch` makan **`126 detik`** (> timeout `60s`), sedangkan `git ls-files --stage -z` untuk seluruh `38.163` file cuma **`439 ms`**. Selalu simpan `GitBlobSHA1` di `ExternalEntry` dan bandingkan OID via `ls-files --stage -z`!
14. **Windows `git gc --auto` pipe hang trap:** Commit besar (`> 6.700` loose objects) memicu background `git gc --auto` yang mewarisi stdout/stderr pipe pada `exec.Command`, sehingga Go sidecar hang sampai timeout `120s` walau commit selesai `< 1s`. Selalu jalankan `commit`/`pull`/`fetch` dengan `-c gc.auto=0` (dan `commit -q`).
15. **Onboarding New Workspace `.dbsync.json` overwrite trap:** Di `SettingsModal` mode *New Workspace*, selalu auto-load `.dbsync.json` saat `repoPath` di-blur (dan guard `preserveExistingTeamConfig` di `handleSave`) agar config tim tidak tertimpa default kosong saat dev baru clone repo.
16. **Partial lockfile trap:** `SyncLockFileForStaged` tidak boleh membuat `.dbsync.lock` parsial pada repo eksisting (`hasHEAD == true`) yang belum punya `.dbsync.lock` — wajib lewat `Generate .dbsync.lock` (`dbsync/lockfile/export`) terlebih dulu agar tidak menjadi lockfile 1 baris yang menyesatkan.

---

## 6. Start Here (Langkah Rekomendasi Berikutnya)

1. **Uji Nyata `v0.1.28` di DBX Desktop:**
   - Install `dist\io.ngods.dbsync-0.1.28-windows-x64.dbxp`, buka repo eksisting (`pg-172.31.93.221-mcgdata` / `pg-172.31.93.221-oti`), pastikan `Settings → Save` saat ubah field lokal tidak memunculkan `M .dbsync.json`.
   - Pastikan `.dbsync.json` (`"lockfile": true`) & `.dbsync.lock` ter-commit di repo DB (untuk dev baru clone tanpa initial sync).
2. **Publikasi ke `t8y2/dbx-store`:**
   - Buat GitHub Release tag `v0.1.28` → reusable workflow `plugin-release.yml` otomatis build unsigned `.dbxp` & `release-candidates.json` → buka 1 PR kandidat ke `t8y2/dbx-store:main` (signing Ed25519 resmi dilakukan CI `dbx-store` setelah review).
3. **Direct Driver Fallback (Ditunda / Deferred):**
   - Sengaja di-skip saat ini. Spesifikasi desain lengkap (`pgx/v5`, pure-Go `go-ora/v2`, reuse `QueryStep`/`DialectPlanner`, dan penyimpanan DSN di `internal/creds` cross-platform OS keyring) sudah terdokumentasi di [PLAN.md](file:///D:/ngods/dbsync-dbx/docs/PLAN.md#ditunda-deferred--spesifikasi-desain-direct-driver-fallback).
