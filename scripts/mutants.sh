#!/bin/sh
# Planted-bug runs: each mutation breaks one rule in a scratch copy of the
# source; the named packages' tests must then fail. Prints a table and
# exits non-zero if any mutant survives or does not apply.
set -eu
cd "$(dirname "$0")/.."
root=$(pwd)
work="${TMPDIR:-/tmp}/brinewell-mutants.$$"
trap 'rm -rf "$work"' EXIT
survived=0
mutate() { # file, sed expression, packages, description
  rm -rf "$work"; mkdir -p "$work"
  cp -R "$root/go.mod" "$root/labels" "$root/chunk" "$root/vfs" "$root/wal" "$root/index" "$root/storage" "$root/tsdb" "$root/promql" "$root/ref" "$work/"
  sed "$2" "$root/$1" > "$work/$1"
  if cmp -s "$root/$1" "$work/$1"; then echo "NOT APPLIED  $4"; survived=1; return; fi
  if (cd "$work" && go test -short -count=1 $3 >/dev/null 2>&1); then
    echo "SURVIVED     $4"; survived=1
  else
    echo "killed       $4"
  fi
}
mutate chunk/xor.go 's/lead = 31 \/\/ the field is 5 bits wide/lead = lead \/\/ the field is 5 bits wide/' ./chunk "Gorilla XOR: leading zeros not capped at 31"
mutate chunk/xor.go 's/case dod >= -63 \&\& dod <= 64:/case dod >= -64 \&\& dod <= 64:/' ./chunk "Gorilla: delta-of-delta bucket off by one"
mutate promql/functions.go 's/threshold := avgInterval \* 1.1/threshold := avgInterval * 1.0/' "./promql ./ref" "rate: extrapolation threshold 1.0 instead of 1.1"
mutate promql/functions.go 's/if durationToZero < durationToStart {/if false \&\& durationToZero < durationToStart {/' "./promql ./ref" "rate: counter extrapolated below zero"
mutate labels/matcher.go 's/regexp.Compile("^(?s:" + value + ")$")/regexp.Compile(value)/' ./labels "regex matchers not anchored"
mutate tsdb/block.go 's/for i := 0; i < len(s.Samples); i++ {/for i := 0; i < len(s.Samples)-1; i++ {/' ./tsdb "compaction drops each series' last sample"
mutate index/postings.go '/default:/{n;n;s/i++/i += 2/;}' ./index "postings intersection skips an element after a match"
mutate wal/wal.go 's/if crc != binary.LittleEndian.Uint32(rest\[4:8\]) {/if false \&\& crc != binary.LittleEndian.Uint32(rest[4:8]) {/' ./wal "WAL checksum not verified"
mutate tsdb/db.go 's/ss := filterTombstones(s.read(mint, maxt), h.tombs\[ref\])/ss := s.read(mint, maxt)/' ./tsdb "tombstones ignored in the head"
mutate tsdb/compact.go 's/if len(members) < 2 || db.head.empty() || db.head.mint < end {/if len(members) < 2 {/' ./tsdb "level compaction runs over a window the head still writes into"
mutate promql/engine.go 's/if p.T <= te-ev.lookback || storage.IsStale(p.V) {/if p.T <= te-ev.lookback {/' "./promql ./ref" "staleness markers ignored"
mutate promql/engine.go 's/for a < b \&\& pts\[a\].T <= te-ms.Range {/for a < b \&\& pts[a].T < te-ms.Range {/' ./ref "range window closed on the left"
exit $survived
