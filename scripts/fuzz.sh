#!/bin/sh
# Runs every fuzz target for the given time each (default 10s).
set -eu
cd "$(dirname "$0")/.."
t="${1:-10s}"
go test -run XXX -fuzz '^FuzzDecode$' -fuzztime "$t" ./chunk
go test -run XXX -fuzz '^FuzzReader$' -fuzztime "$t" ./wal
go test -run XXX -fuzz '^FuzzParse$' -fuzztime "$t" ./promql
