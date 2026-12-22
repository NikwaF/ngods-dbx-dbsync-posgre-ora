# Session Handoff — `dbsync-dbx` (`io.ngods.dbsync`)

Dokumen ringkas untuk melanjutkan pengembangan di sesi baru tanpa kehilangan konteks. Baca [PLAN.md](file:///D:/ngods/dbsync-dbx/docs/PLAN.md) untuk detail arsitektur & roadmap lengkap.

---

## 1. Status Saat Ini (`v0.1.16`)

- **Workspace:** `D:\ngods\dbsync-dbx`
- **Plugin terakhir ter-package:** `dist\io.ngods.dbsync-0.1.16-windows-x64.dbxp` (unsigned review candidate)
- **Baru di `v0.1.16`:**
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

## 3. Data Uji Nyata yang Sudah Berjalan

1. **PostgreSQL — `D:\ngods\db\172.31.93.221_mcgdata`**
   - Remote: `git@gitea1.indomaret.lan:niko/172.31.93.221_mcgdata_oti.git` (`master` → `origin/master`)
   - Workspace: `ws-1797911141493` (`postgres · dev`, `defaultDatabase: "mcgdata"`)
   - State: `states\ws-1797911141493.json` (compact JSON, MD5 fingerprint aktif)
   - Isi: **~29.637 file `.sql`** (`mcgdata` + `oti`)
2. **Oracle 11g — `D:\ngods\db\oracle-db168-mcgdata`**
   - Remote: `git@gitea1.indomaret.lan:niko/oracle-db168-mcgdata.git` (`master` → `origin/master`)
   - Workspace: `ws-1797919153541` (`oracle · prod`, `defaultDatabase: "mcgdata"`) — duplikat `ws-1797919436194` & key stale `mcgpri.*` sudah dibersihkan
   - State: `states\ws-1797919153541.json` (**16.756** objek, semua ber-fingerprint)
   - Isi: `10.632` tables, `3.382` indexes, `1.156` views, `700` functions, `664` sequences, `90` packages, `80` package bodies, `39` procedures, `13` matviews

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
```

> Saat menaikkan versi, update **keduanya**: `manifest.json` (`"version"`) dan `backend/main.go` (`pluginVersion`).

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
8. **Git timeouts untuk repo besar:** `Stage`/`Unstage` `120s`, `Commit` `120s` (UI `180s`), `Push` `180s`, dan semua error/output Git tercatat di Verbose Sync Log Drawer.
9. **Escaping `%` di Go `fmt.Sprintf`:** Di query SQL dengan `LIKE 'SYS_C%%'`, selalu gunakan `%%`.

---

## 6. Start Here (Langkah Rekomendasi Berikutnya)

1. **Uji Nyata Fase 4 (`↑ Deploy`) di DBX Desktop:**
   - Install `dist\io.ngods.dbsync-0.1.16-windows-x64.dbxp`, coba edit 1 file view/procedure/table lokal → buka tombol **`↑ Deploy`** → verifikasi diff `ALTER TABLE` / `CREATE OR REPLACE`, Branch-Env Guard, Copy SQL, Export `migrations/*.sql`, dan eksekusi di DBX SQL Editor lalu `● Live` auto-reconcile.
2. **Publikasi ke `t8y2/dbx-store`:**
   - Push repo ke GitHub, buat GitHub Release tag `v0.1.16` → reusable workflow `plugin-release.yml` otomatis build unsigned `.dbxp` & `release-candidates.json` → buka 1 PR kandidat ke `t8y2/dbx-store:main` (signing Ed25519 resmi dilakukan CI `dbx-store` setelah review).
3. **Direct Driver Fallback (Ditunda / Deferred):**
   - Sengaja di-skip saat ini. Spesifikasi desain lengkap (`pgx/v5`, pure-Go `go-ora/v2`, reuse `QueryStep`/`DialectPlanner`, dan penyimpanan DSN di `internal/creds` cross-platform OS keyring) sudah terdokumentasi di [PLAN.md](file:///D:/ngods/dbsync-dbx/docs/PLAN.md#ditunda-deferred--spesifikasi-desain-direct-driver-fallback).
