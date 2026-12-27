# Handoff: hasil review v0.1.29 → rencana v0.1.30

> **Status 2026-12-27:** Prioritas 1 (item 1 sampai 6) dan bug Discard selesai, belum di-commit. Rincian di [LANJUTAN.md](LANJUTAN.md). Prioritas 2 dan 3 belum dikerjakan. Isi di bawah adalah hasil review awal.

Tanggal: 2026-12-26. Basis: `main` @ `d8c2afd` (v0.1.29).
Konteks umum, toolchain, dan gotchas tetap di `docs/HANDOFF.md`. Arsitektur di `docs/PLAN.md`.

## Status

- Permintaan user: pelajari docs dan proyek, cari skenario yang belum terpikir atau bisa ditingkatkan. Review selesai.
- **Belum ada kode yang diubah.** Folder ini satu-satunya tambahan dan belum di-commit.
- `go test ./...` lulus di salinan backend. Frontend (`npm run check`/`build`) tidak dijalankan.
- Saya mengusulkan item 1-6 sebagai v0.1.30 sebelum publikasi ke `dbx-store`. **User belum menjawab usulan itu**; ia meminta handoff ini untuk sesi baru.
- Saya berjanji menunjukkan skema nama file trigger ke user sebelum menerapkannya (item 4), karena file di repo DB akan berganti nama.

Tanda: **[TES]** terbukti lewat tes di `repro/`. **[BACA]** dari membaca kode, belum diuji ke DB asli.

## Prioritas 1: hasil salah tanpa peringatan

1. **[TES] Sync bisa menghapus massal.** `backend/internal/sync/engine.go:385`, guard mensyaratkan `matchedInDB == 0 && len(seen) > 0`.
   - DB membalas 0 objek: 50/50 file terhapus. Hanya 1 yang cocok: 49/50 terhapus.
   - [BACA] Bisa tercapai bila schema hasil filter kosong: `runHostSync` di `src/lib/api.ts` tetap finalize dengan `complete=true`.
   - File yang diedit lokal menjadi konflik, tidak dihapus.
   - Usulan: 0 objek atau penghapusan di atas ambang (mis. 10%) butuh konfirmasi user.
2. **[TES] Deploy tabel kosong bila perubahan sudah di-commit.** `buildTableMigrationWithPrev` di `backend/internal/deploy/preview.go:453` membandingkan dengan `git HEAD`; hasilnya 0 `ALTER`.
   - Usulan: bandingkan dengan snapshot DB terakhir lewat `TrackedObject.GitBlobSHA1` + `git cat-file`. Blob hanya ada bila pernah di-stage/commit, jadi perlu fallback dengan peringatan.
3. **[TES] Normalisasi merusak DDL tabel Oracle.** `reOraLogging` di `backend/internal/ddl/normalizer.go` tanpa batas kata: `LOGGING_LEVEL` → `_LEVEL`, `COMPRESS_TYPE` → `_TYPE`.
   - [BACA] Regex storage/tablespace lain juga jalan pada view, matview, dan type; periksa risiko yang sama.
   - [BACA] `VARCHAR2(n CHAR)` memakai `DATA_LENGTH` (byte), bukan `CHAR_LENGTH`. Lihat query `ora_columns` dan `formatOracleDataType` di `oracle.go`.
4. **[TES] Trigger PG bernama sama saling menimpa.** Key dan path tidak memuat nama tabel; 2 trigger menghasilkan 1 file.
   - Perubahan menyentuh fingerprint, query katalog, targeted, verifyDrop, `ObjectRef`, lockfile, dan DROP di deploy.
   - [TES] Terkait: `"Users"` dan `users` mendapat path yang sama karena nama PG di-lowercase.
5. **[TES] Gagal tulis file tidak dicoba lagi.** `ApplySnapshotWithOrigin` di `engine.go` mengisi `st.Objects` (sekitar baris 764) sebelum menulis file (sekitar baris 801).
   - Setelah gagal: fingerprint sudah baru, sync berikutnya 0 perubahan, isi disk masih lama.
   - Usulan: perbarui state hanya untuk file yang berhasil ditulis; tulis lewat temp + rename.
6. **[BACA] Drop objek Oracle oleh orang lain tidak pernah direkonsiliasi.** `src/lib/api.ts:1027` memaksa `dbAllComplete = false`, dan `complete` ke `fp/diff` hanya true untuk Postgres.
   - `ALL_OBJECTS` bergantung privilege: grant yang dicabut tampak seperti drop. Kerjakan setelah guard item 1.

## Prioritas 2: keamanan deploy dan kerja tim

- **[BACA]** Drift dihitung terhadap sync terakhir, bukan DB saat ini, sehingga deploy bisa menimpa perubahan orang lain. Usulan: cek ulang fingerprint objek terpilih sebelum membuat script.
- **[TES]** Objek dari beberapa database PG masuk ke satu `BEGIN…COMMIT` tanpa pemisah atau peringatan.
- **[TES]** `buildDropStatement` tidak meng-quote nama (`"Users"` → `DROP TABLE public.Users`, dibaca PG sebagai `users`) dan tidak menyertakan signature untuk fungsi overload.
- **[TES]** Marker konflik merge di `.dbsync.lock` diabaikan; entri terakhir menang tanpa error (`ReadLockFile`, `state/lockfile.go`).
- **[BACA]** Urutan deploy dalam satu tipe alfabetis, bukan berdasarkan dependensi view/FK.
- **[BACA]** SDK menjalankan tiap RPC di goroutine sendiri, sedangkan map `st.Objects` dipakai tanpa lock. Potensi `concurrent map` crash; belum direproduksi dan belum disampaikan ke user.

## Prioritas 3: cakupan

- **[BACA]** DDL tabel PG belum merekam identity, generated column, partisi, dan RLS.
- **[BACA]** Belum didukung: synonym dan grant (Oracle); domain, extension, aggregate, dan grant (PG).
- **[TES]** Parser realtime (`ddl/parser.go`) melewatkan atau salah membaca: nama huruf besar tanpa kutip (PG), `ALTER TABLE … RENAME`, `DROP TABLE a, b`, index di schema non-default, DDL dalam blok `DO`.

## Ide fitur yang sudah disampaikan ke user

Perbandingan antar-environment, riwayat dan pemulihan per objek, resolusi konflik tiga arah, pemindaian secret sebelum commit, script rollback per deploy.

## Menjalankan ulang tes pembuktian

`repro/*.go.txt` adalah tes eksplorasi: hanya mencetak hasil dengan `t.Log`, jadi selalu PASS. Baca outputnya, lalu ubah menjadi regression test dengan assertion.

1. Salin `backend/` ke folder sementara di luar repo.
2. Salin `repro/<pkg>_zz_test.go.txt` ke `internal/<pkg>/zz_test.go` untuk `deploy`, `sync`, dan `state`.
3. Pastikan `C:\Users\USER\AppData\Local\Programs\go\bin` ada di depan `PATH`, lalu dari salinan itu:
   `go test -count=1 ./internal/deploy ./internal/sync ./internal/state -run TestZ -v`

## Catatan

- `docs/HANDOFF.md` bagian 6 dan roadmap `docs/PLAN.md` masih menyebut v0.1.28 untuk uji/rilis, padahal versi saat ini v0.1.29.
- Saat rilis, naikkan versi di `manifest.json` dan `pluginVersion` di `backend/main.go`.
