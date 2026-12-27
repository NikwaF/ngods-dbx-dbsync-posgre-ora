# Panduan Tim — DB Git Sync (`io.ngods.dbsync`)

Panduan ringkas untuk onboarding developer baru, penggunaan `.dbsync.lock` (tanpa initial full sync), workflow harian, dan pengelolaan workspace.

---

## 1. Setup Sekali untuk Maintainer (Repo yang Sudah Ada)

Jika repo Git sudah berisi file `.sql` hasil `Sync Now` tetapi belum punya `.dbsync.lock`:

1. Buka workspace repo di **DB Git Sync** (minimal `v0.1.27`).
2. Klik tombol **`Generate .dbsync.lock`** di banner biru atas *(atau di **Settings (gear) → Repository & Git → Team Sync Lockfile**)*.
3. Pastikan **kedua file konfigurasi** ini ikut di-stage, di-commit, dan di-push ke remote Git:
   - `.dbsync.json` (filter database, schema, object types, normalisasi, branch guards)
   - `.dbsync.lock` (baseline fingerprint, content hash, dan Git blob SHA-1 — TSV terurut 1 baris/objek)

> **Aman di-commit:** `.dbsync.lock` **tidak** menyimpan `connectionId`, `workspaceId`, kredensial, ataupun path folder lokal.

---

## 2. Onboarding Developer Baru (Tanpa Initial Sync)

Untuk model **shared DB** (mis. semua dev terhubung ke server DB dev/staging yang sama):

1. `git clone` repo Git DB tersebut ke folder lokal mana saja.
2. Buka tab **DB Git Sync** di DBX Desktop → klik **`+`** (*New Workspace*).
3. Pilih **DBX Connection** milikmu sendiri *(nama profile koneksi bebas berbeda dari dev lain)*.
4. Paste path folder hasil clone ke **Local Git Repository Path** lalu keluar dari kolom input (`blur` / klik kolom lain):
   - Plugin otomatis memuat **`.dbsync.json`** tim (filter DB/schema/object types tidak perlu diatur ulang).
   - Plugin otomatis mendeteksi **`.dbsync.lock`** (dan mengisi `defaultDatabase` jika masih kosong).
5. Klik **Save Settings**.
   - State lokal (`states/<ws>.json`) dan **Fuzzy Finder** langsung terisi otomatis dari `.dbsync.lock`.
   - **Tidak perlu initial full `Sync Now`** — `Ctrl+K`, `↑ Deploy`, dan delta `Sync Now` langsung siap dipakai!
   - Mengubah pengaturan lokal (nama workspace, koneksi DBX, polling, environment tag) **tidak akan** menulis ulang `.dbsync.json` sehingga working tree tetap bersih.

---

## 3. Workflow Harian

- **Ganti workspace cepat:** tekan **`Ctrl+Shift+O`** → ketik multi-token fuzzy (mis. `pg oti prod`) → `↑`/`↓` atau `Ctrl+N`/`Ctrl+P` → `Enter`.
- **Cari objek / isi SQL:** tekan **`Ctrl+K`** (atau `Ctrl+P`) → filter chip tipe objek + preview SQL langsung.
- **Realtime (`● Live`):** setiap DDL yang kamu jalankan di DBX SQL Editor otomatis tersimpan ke folder lokal dan masuk grup **`MY CHANGESET`**.
- **Commit di plugin:** saat kamu klik **Commit** / **Commit & Push**, plugin otomatis memperbarui `.dbsync.lock` **khusus untuk file `.sql` yang sedang di-stage** lalu men-stage & memasukkannya ke commit yang sama. Commit selektif (`My Changeset` saja) tidak akan membocorkan perubahan `External DB Updates` yang belum di-commit.
- **Setelah `git pull` / pindah branch:** plugin otomatis mendeteksi perubahan `.dbsync.lock` dan melakukan **smart-merge** ke state lokal:
  - File yang bersih (clean) diperbarui sesuai `.dbsync.lock` terbaru.
  - File yang sedang kotor / belum di-commit (dirty) tetap mempertahankan state lokal kamu agar tidak muncul konflik palsu.
- **Sync dari perubahan DB orang lain:** klik **`Sync Now`** → hanya delta yang berubah dibanding state/`.dbsync.lock` yang di-fetch, lalu masuk grup **`EXTERNAL DB`**.
  - Jika kamu tidak ingin menyimpan perubahan tersebut, gunakan **Discard** atau **Discard & Pull** di header `EXTERNAL DB`. Mulai `v0.1.30`, `Sync Now` berikutnya mengambil lagi versi DB yang di-discard.
- **Objek yang hilang dari DB:** bila banyak objek tidak ditemukan (atau di Oracle, berapa pun jumlahnya), `Sync Now` menampilkan daftar dan meminta konfirmasi sebelum menghapus file. Periksa dulu koneksi, filter schema, dan hak akses.
- **Upgrade ke `v0.1.30`:** sebaiknya seluruh tim upgrade bersamaan. `Sync Now` pertama mengambil ulang objek yang terdampak satu kali. Anggota yang masih memakai versi lama bisa mengembalikan DDL, fingerprint, atau nama file format lama ke repo.
  - **File trigger PostgreSQL berganti nama** menjadi `<tabel>__<trigger>.sql`. Cukup satu orang yang `Sync Now` → **Stage** di header `EXTERNAL DB` → commit → push (file lama dan baru dalam satu commit); yang lain tinggal pull, atau `Discard & Pull` bila sudah terlanjur sync.
- **Deploy dari Git → DB:** klik **`↑ Deploy`** → pilih objek (urutan eksekusi `1. Types & Sequences` → `7. Drops`) → salin/export SQL migrasi → jalankan di **DBX SQL Editor** *(karena `host.data:read` bersifat read-only)*.

### Kalau Terpaksa Commit Lewat Terminal (`git` CLI)
Jika suatu saat kamu melakukan `git add`/`commit`/`push` dari terminal di luar plugin:
1. Sebelum commit dari terminal, buka **Settings → Repository & Git** lalu klik **`Sync .dbsync.lock`** (supaya `.dbsync.lock` ikut ter-update).
2. Stage `.dbsync.lock` bersama file `.sql` yang kamu commit.

*(Untuk mematikan `.dbsync.lock` pada repo tertentu, uncheck **Enabled** di Settings → Repository & Git, atau set `"lockfile": false` di `.dbsync.json`.)*

---

## 4. Menghapus Workspace Lama

Menghapus folder repo di Windows Explorer **tidak** menghapus entry workspace dari dropdown plugin. Untuk menghapusnya dengan bersih:

1. Pilih workspace yang mau dihapus dari **Workspace Picker** (`Ctrl+Shift+O`).
2. Klik ikon **Settings (gear)** di kanan atas topbar.
3. Klik tombol merah **`Delete Workspace`** di kiri bawah modal.

> **Hati-hati:** tombol `Delete Workspace` langsung menghapus tanpa dialog konfirmasi. Folder Git lokal tidak ikut terhapus — yang dibersihkan hanya entry di `workspaces.json`, cache `states/<id>.json`, `attribution/<id>.json`, dan kredensial OS keyring (jika ada).

---

## 5. Daftar Shortcut Keyboard

| Shortcut | Fungsi |
| :--- | :--- |
| `Ctrl+Shift+O` (`Cmd+Shift+O`) | Buka / tutup **Workspace Picker** (fzf) |
| `Ctrl+K` / `Ctrl+P` | Buka **Fuzzy Finder** (nama objek & isi SQL) |
| `↑` / `↓` atau `j` / `k` | Pindah baris di daftar changes |
| `Space` / `s` | Stage / Unstage file terpilih |
| `/` | Fokus ke kotak filter changes |
| `r` | Refresh Git status |
| `Ctrl+Enter` | Commit staged changes |
| `Ctrl+Shift+Enter` | Commit & Push staged changes |
| `Esc` | Tutup popover / reset multi-select |

---

## 6. Lokasi Data Lokal Plugin (Tidak Di-commit)

- **Windows:** `%APPDATA%\com.dbx.app\plugin-data\io.ngods.dbsync\`
- **macOS:** `~/Library/Application Support/com.dbx.app/plugin-data/io.ngods.dbsync/`
- **Linux:** `~/.config/com.dbx.app/plugin-data/io.ngods.dbsync/`

Berisi:
- `workspaces.json` — daftar mapping lokal (nama workspace, `connectionId`, `repoPath`, `environment`)
- `states/<workspaceId>.json` — cache state lokal per workspace
- `attribution/<workspaceId>.json` — penanda `My Changeset` vs `External DB Updates` & konflik lokal
