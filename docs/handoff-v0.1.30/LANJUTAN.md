# Lanjutan v0.1.30: pekerjaan A dan B (selesai)

Ditulis 2026-12-27. Baca ini dulu; `HANDOFF.md` di folder yang sama berisi hasil review aslinya.

## Status

- Prioritas 1 item 1 sampai 6 dan bug Discard: **selesai dikodekan**. `go vet`, semua tes Go, `npm run check`, dan `npm run build` lolos.
- **Belum di-commit.** Semua ada di working tree branch `main` (basis `d8c2afd`, v0.1.29). Jangan `git checkout`/`restore`/`stash` tanpa memastikan perubahan ini aman.
- Simulasi ganti nama pada salinan repo asli (lock + file trigger): 57 + 941 + 95 trigger pindah pada sync pertama, 0 penghapusan, 0 konflik, dan sync kedua tidak mengambil apa pun. Tiga path yang bentrok huruf besar/kecil kini terpisah.
- **Belum diuji:** query PG/Oracle baru ke DB asli, dan dialog hapus serta tampilan UI di dalam DBX.

### Yang perlu diketahui sebelum rilis

- Seluruh tim harus upgrade bersamaan. v0.1.29 di repo yang sama akan mengembalikan nama file trigger lama.
- Trigger yang di-drop atau di-`RENAME` di DB sebelum `Sync Now` pertama setelah upgrade baru dirapikan oleh `Sync Now`, bukan oleh realtime.
- PG 15+: trigger pada tabel berpartisi juga muncul di tiap partisi, dan masing-masing mendapat file sendiri. Belum dicoba di DB asli.

### Tempat kode

| Bagian | Lokasi (`backend/`) |
|---|---|
| Discard: baseline baru, objek yang di-drop, Discard & Pull | `internal/sync/discard.go`, `main.go` (`stagedLocalEdits`) |
| Nama trigger dari SQL, kunci, dan path | `internal/ddl/trigger.go`, `mapper.go`, `parser.go` |
| Bentrok nama file (`~hash`) | `internal/ddl/clash.go` |
| Ganti nama satu kali | `internal/sync/rename.go`, `state/lockfile.go` (`renamedTriggers`) |
| Tes alur penuh pada repo Git sungguhan | `main_test.go` |

## Keputusan user (2026-12-27)

- Skema trigger PG `<schema>/triggers/<tabel>__<trigger>.sql`: **disetujui**.
- Bug Discard di bawah: **diperbaiki di v0.1.30**.
- Syarat sejak awal, masih berlaku:
  - Performa tidak boleh turun. Bandingkan setelah tiap item; kalau lebih lambat dari 5% di luar noise, cari cara lain dulu.
  - Temp + rename hanya untuk menimpa file lama.
  - Lock jangan ditahan saat query DB atau tulis disk.
  - Siapkan pengambilan ulang satu kali untuk item 4 (untuk item 3 sudah ada).

## Pekerjaan A (selesai): Discard EXTERNAL DB tidak kembali saat Sync Now

Gejala: DB v2, file v2 (belum di-commit), HEAD v1. Discard mengembalikan file ke v1. Sync Now berikutnya tidak menulis v2, dan Deploy menawarkan v1 sebagai perubahan ke DB. Sudah ada sejak v0.1.29.

- Penyebab: `InvalidateDiscardedExternal` (`backend/internal/sync/engine.go`) hanya mengosongkan `Fingerprint`. `ContentHash` tetap milik v2, sehingga `ApplySnapshotWithOrigin` menganggap file sudah benar selama file ada di disk.
- Gejala kedua: bila DB berubah lagi menjadi v3, muncul CONFLICT palsu, padahal user tidak mengedit apa pun.
- Usulan: setelah discard, isi `ContentHash` dan `GitBlobSHA1` sesuai isi file di disk (versi HEAD), dan `Fingerprint` tetap kosong. **Jangan sekadar mengosongkan `ContentHash`**: file akan dianggap editan lokal dan menjadi CONFLICT.
- Kasus yang belum diuji: discard untuk objek yang sudah di-drop di DB (`ext.Deleted`). File kembali, tetapi objeknya sudah tidak ada di state, jadi kemungkinan Deploy menawarkan membuatnya lagi.
- Pastikan juga `Discard & Pull` (`dbsync/git/discardExternal`) tetap benar, dengan dan tanpa `.dbsync.lock` ikut berubah.
- Repro awal: `repro/discard_external_test.go.txt` (memakai API lama; penggantinya `TestDiscard*` di `backend/main_test.go`).
- Setelah selesai, ubah bagian `#eksternal` di `docs/panduan-operasional.html`: peringatan dan langkah pemulihan Discard hanya berlaku untuk v0.1.29.

## Pekerjaan B (selesai): nama file trigger PG (item 4)

Skema yang disetujui:

- `<schema>/triggers/<tabel>__<trigger>.sql` untuk **semua** trigger PG, bukan hanya yang bentrok. Oracle tidak berubah.
- Objek PG yang namanya hanya beda huruf besar/kecil (`"Users"` vs `users`, semua tipe): nama yang mengandung huruf besar diberi akhiran hash pendek, misalnya `users~3fa9c1.sql`. Hanya bila benar-benar bentrok.
- Pergantian nama diproses sebagai pindah file: tidak memicu konfirmasi hapus massal, dan file yang diedit lokal tetap disimpan.
- Trigger diambil ulang satu kali.

Fakta dari repo user (hanya dibaca): 57 + 941 + 95 = 1.093 file trigger. Tidak ada nama yang memuat `__`, nama file baru terpanjang 70 karakter, tidak ada bentrok baru. Ada 3 path yang bentrok huruf besar/kecil.

Usulan (belum dicoba): simpan nama tabel di `ObjectRef.Signature` untuk trigger PG. Field itu sudah ikut `Key()` dan sudah punya kolom di `.dbsync.lock`, jadi format lock tidak berubah.

Tempat yang tersentuh:

| Bagian | Lokasi |
|---|---|
| Path | `backend/internal/ddl/mapper.go` `RelativePath` |
| Fingerprint, katalog selektif, katalog penuh | `backend/internal/sync/postgres.go` sekitar 141, 384, 575 (batch memakai `chunkPairs`/`tupleExpr`) |
| Targeted, verifyDrop | `postgres.go` sekitar 800 dan 835 |
| Parse hasil | `postgres.go` sekitar 1009 |
| Event realtime | `backend/internal/ddl/parser.go` (`ON <tabel>` belum diambil); `dbsync/plan/verifyDrop` dan `dbsync/apply/dropIfMissing` di `main.go` belum mengirim `Signature` |
| Path ke objek | `backend/internal/deploy/drift.go` `parseObjectRefFromPath`: semua setelah `__` dibuang, jadi trigger perlu cabang sendiri |
| DROP | `backend/internal/deploy/preview.go` sekitar 421, masih `ON <table_name>` |
| UI | `src/lib/pathUtils.ts` `parseObjectPath` |

Jebakan:

- Kunci lama dan baru berbeda, jadi trigger lama tampak hilang dari DB. Tangani sebelum `holdDeletes` (`delete_guard.go`), kalau tidak 1.093 trigger akan memicu konfirmasi hapus.
- Bila dua trigger dulu berbagi satu file, hanya salah satunya yang isinya cocok dengan file lama.
- Entri kunci lama di `.dbsync.lock` milik rekan akan masuk lagi saat merge (`HydrateOrMergeFromLock`).
- `removeMovedFile` (`files.go`) sudah menjaga file yang diedit lokal; pakai lagi.
- Pola penanda satu kali ada di `backend/internal/ddl/fingerprint_rev.go`.

## Benchmark

`bash docs/handoff-v0.1.30/bench/ab.sh <folder-di-luar-repo> 38kSyncNoChange 6 8x`

- Skrip membangun baseline dari `d8c2afd` dengan benchmark yang sama. Jalankan sendirian, tanpa beban lain.
- Nama lain: `38kSyncOverwriteSettled` dan `38kSyncCreate` (pakai `3x`), `38kNormalize`; paket `deploy`: `38kDrift`, `38kPreview`.
- Antivirus membuat angka tulis file sangat berisik. Dua putaran saja pernah menunjukkan +13% yang ternyata noise. Pakai minimal 6 putaran dan bandingkan median.
- Hasil akhir A + B terhadap v0.1.29 (median, minimal 6 putaran):

| Benchmark | v0.1.29 | v0.1.30 | Selisih |
|---|---|---|---|
| Sync tanpa perubahan | 205 ms | 175 ms | -14,7% |
| Normalisasi PG / Oracle | 412 / 841 ms | 361 / 468 ms | -12% / -44% |
| Drift | 102 ms | 100 ms | -2,1% |
| Preview 200 tabel | 1354 ms | 577 ms | -57% |
| Timpa 500 file lama | 823 ms | 847 ms | +2,9% |
| Buat 1000 file | 905 ms | 891 ms | -1,6% |

- B semula terukur +7,2% pada sync tanpa perubahan. Penyebab yang ditemukan: pencarian bentrok nama (sekitar 2%) dan noise tulis file. Diimbangi dengan `scopeFilter` di `engine.go`, yang mengingat hasil filter schema/tipe.

## Langkah berikutnya

1. Uji paket di DBX pada DB asli: Sync Now pertama (ganti nama trigger), Discard lalu Sync Now, dan dialog hapus.
2. Commit hanya bila user meminta. Rilis setelah uji di atas.
3. Bila panduan diubah lagi, perbarui juga salinan online: https://claude.ai/artifact/WKV39nFyvzE3Y4rmvBbZRR
4. Sisa temuan review: Prioritas 2 dan 3 di `HANDOFF.md`.

Lingkungan: pakai Go di `C:\Users\USER\AppData\Local\Programs\go\bin` (yang di `C:\Program Files\Go` versi 1.17). Repo di `D:\ngods\db` adalah repo DB asli: hanya dibaca.
