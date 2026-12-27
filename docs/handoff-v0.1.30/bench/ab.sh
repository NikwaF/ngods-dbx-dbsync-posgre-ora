#!/bin/bash
# Bandingkan biner baseline (v0.1.29) dengan kode sekarang, berselang-seling.
# Pakai: bash ab.sh <folder-kerja> [regex benchmark] [putaran] [iterasi] [paket: sync|deploy]
# Folder kerja harus di luar repo. Biner base_* dibuat sekali; new_* dibangun ulang tiap kali.
set -e
export PATH="/c/Users/USER/AppData/Local/Programs/go/bin:$PATH"
W=$1; F=${2:-38kSyncNoChange}; R=${3:-6}; N=${4:-8x}; P=${5:-sync}
BE=$(cd "$(dirname "$0")/../../../backend" && pwd); mkdir -p "$W"; W=$(cd "$W" && pwd)
if [ ! -f "$W/base_$P.exe" ]; then
  mkdir -p "$W/base_src"; (cd "$BE" && git archive d8c2afd . ) | tar -x -C "$W/base_src"
  cp "$BE/internal/sync/bench38k_test.go" "$W/base_src/internal/sync/"
  cp "$BE"/internal/deploy/bench*_test.go "$W/base_src/internal/deploy/"
  (cd "$W/base_src" && go test -c -o "$W/base_$P.exe" ./internal/$P)
fi
(cd "$BE" && go test -c -o "$W/new_$P.exe" ./internal/$P)
rm -f "$W"/res_base.txt "$W"/res_new.txt
for r in $(seq "$R"); do
  O="base new"; [ $((r%2)) = 0 ] && O="new base"
  for v in $O; do "$W/${v}_$P.exe" -test.run '^$' -test.bench "$F" -test.benchtime "$N" | grep ns/op >> "$W/res_$v.txt"; done
done
python - "$(cygpath -m "$W")" <<'PY'
import re,sys,statistics as st
def L(v):
    d={}
    for l in open(f'{sys.argv[1]}/res_{v}.txt'):
        m=re.match(r'Benchmark(\S+?)(?:-\d+)?\s+\d+\s+(\d+) ns/op',l)
        if m: d.setdefault(m[1],[]).append(int(m[2])/1e6)
    return d
a,b=L('base'),L('new')
for k in a: print(f"{k}: base {st.median(a[k]):.0f} ms, new {st.median(b[k]):.0f} ms, median {100*(st.median(b[k])/st.median(a[k])-1):+.1f}%  {sorted(map(round,a[k]))} vs {sorted(map(round,b[k]))}")
PY
