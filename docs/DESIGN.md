# Design

Brinewell is a single-node time-series database in the shape of the
Prometheus TSDB: a write-ahead log, an in-memory head block, immutable
on-disk blocks, and a PromQL engine on top. It uses only the Go standard
library. The byte layouts are in [FORMAT.md](FORMAT.md).

## Packages

| Package   | Role |
|-----------|------|
| `chunk`   | Gorilla bit stream: encoder, decoder, field trace for the page |
| `labels`  | label sets, matchers (regular expressions anchored as `^(?s:re)$`, so `.` matches a newline as in Prometheus) |
| `vfs`     | the filesystem interface; `OS` and the crash-simulating `Mem` |
| `wal`     | framed, checksummed log segments; replay with repair |
| `index`   | sorted postings lists, intersection/union/subtraction, symbols, matcher resolution |
| `tsdb`    | head, blocks, commit, delete, compaction, retention |
| `storage` | the series type passed to the engine, and the plain-slice store |
| `promql`  | lexer, parser, engine, per-step kernels |
| `ref`     | the naive reference evaluator and the random workload/query generators |
| `api`     | the HTTP API |

## Write path

`Appender.Commit` takes the database lock, checks every sample (series has
labels, sample not older than the head's lower bound, timestamps strictly
increasing per series, also within the batch), allocates references for
new series, then writes one series record and one samples record in a
single write and fsyncs. Only after the fsync returns does it change the
head. A batch whose record exceeds the WAL's 64 MiB record limit is
refused before anything is written and leaves the database usable. If the
write itself fails the database refuses further writes until it is
reopened, because the log's tail is in an unknown state. A batch is
therefore all or nothing, both in memory and after a crash: its samples
record is one checksummed frame.

The head keeps, per series, closed chunks plus one open encoder. A chunk
closes at 120 samples, as in Prometheus. Head postings are appended in
reference order, so they stay sorted without work.

## Blocks and compaction

`Compact` is called explicitly (the server calls it once a minute), so
tests decide exactly when it runs. It does three things:

1. **Head cut.** While the head spans at least 1.5 block ranges (default
   range 2 h), the oldest aligned range is written as a level-1 block, the
   head drops those samples, and the log is rewritten as a checkpoint in a
   new segment (split into as many records as needed to stay under the
   record limit), after which older segments are removed.
2. **Levelled compaction.** Level L+1 covers aligned windows three times as
   wide as level L. When a window holds two or more level-L blocks and the
   head has nothing before the window's end, the blocks are merged
   (applying their tombstones) into one level-L+1 block, and the sources
   are deleted. Three levels by default: 2 h, 6 h, 18 h.
3. **Retention.** Blocks that end more than the retention period before the
   newest sample are deleted whole.

Every block is written to a temporary directory, synced, and renamed. The
order of operations means a crash at any point leaves either the old state
or the new one, plus harmless leftovers that `Open` cleans up.

Deletes add tombstones: a WAL record for head series, and an atomically
replaced tombstone file for each affected block. Queries filter tombstoned
samples; compaction drops them for good.

## Reading

`index.Select` turns matchers into a sorted list of series IDs. Each
matcher becomes the union of the postings of the values it matches, and
these unions are intersected. A matcher that matches the empty string
(`a!="x"`, `a=~".*"`) must also select series that lack the label, so it is
applied by subtracting the postings of the values it rejects. The parser
requires at least one matcher that does not match the empty string, as
Prometheus does.

`DB.Select` asks every overlapping block and the head, then merges series
with equal labels, taking samples in time order. Blocks are read fully
into memory when opened; there is no mmap and no chunk cache.

## Query engine

The engine evaluates a range query for all steps at once. Each selector
calls `Select` once for the whole range (widened by the lookback or range
and shifted by `offset`/`@`), and walks one cursor per series forward
across the steps: for instant selectors the newest sample in
`(t - 5m, t]`, hidden if it is a staleness marker; for range selectors a
two-pointer window `(t - range, t]` with staleness markers removed. These
are the left-open windows of Prometheus 3. Each node then yields one
vector (or scalar) per step, and operators run step by step.

`rate`, `increase` and `delta` follow Prometheus's `extrapolatedRate`:
counter resets add the value before the reset, the result is extrapolated
to the window edges when the gap is below 1.1 average intervals and by
half an interval otherwise, and for counters the start extrapolation is
then cut at the zero point (in this order, as in Prometheus 3, so the zero
point can only shorten it). `histogram_quantile` ignores count differences
below a relative 1e-12 between buckets, as Prometheus does, so float noise
from `sum(rate(...))` cannot push a quantile into the next bucket.

Binary operators implement one-to-one, many-to-one and one-to-many
matching with `on`/`ignoring` and `group_left`/`group_right`, set
operators, comparison filters and `bool`, with Prometheus's errors for
ambiguous matches. Arithmetic, `bool` comparisons and most functions drop
the metric name immediately (Prometheus 2 behaviour; Prometheus 3 delays
this), and every result is checked for duplicate label sets.

Results are sorted by labels at every step. Prometheus does not promise
an order, so this does not affect compatibility, and it makes summation
order, and so float results, deterministic.

## Testing strategy

- **Known values.** Gorilla's worked example from the paper (field kinds
  and widths), every delta-of-delta bucket edge, bit patterns including
  NaN payloads, negative zero and staleness markers; rate and increase on
  the counters of Prometheus's own `functions.test` (with left-open
  windows); staleness, offset and `@`; aggregations and matching;
  histogram quantiles computed by hand.
- **Crash injection.** `vfs.Mem` counts every written byte and every
  metadata operation, and can stop the world after any number of them; the
  write in progress lands partially. After the crash the disk is rebuilt
  three ways: keeping unsynced bytes, dropping them, or scrambling the last
  unsynced bytes. The tsdb test runs a workload with commits, head cuts,
  checkpoints and a level-2 compaction, crashes it at every point (13,410
  runs), and requires that the database opens, holds exactly the first K
  batches with K the acknowledged count or one more, and accepts writes
  and compaction afterwards. Metadata operations (create, rename, remove)
  are modelled as atomic and durable, which real filesystems only give
  after a directory fsync; the OS implementation syncs the directory after
  renames.
- **Differential testing.** The `ref` package evaluates queries naively:
  data in plain slices, every step evaluated separately by scanning each
  series from its start. 1,500 random range queries over a randomly
  generated workload (counters with resets, gauges, classic histograms,
  jittered scrapes, targets that disappear with staleness markers, one
  delete, a restart, several compactions) must produce bit-identical
  results from the engine over the real storage and from the reference.
  Both sum in the same order, so no tolerance is needed. The reference
  has its own selection, windowing, range functions and simple
  aggregations. `ref.Evaluator.Kernels` swaps the per-step kernels it
  would otherwise share with the engine; `ref/kernels_test.go` plugs in
  independent versions of binary operators with vector matching, topk,
  bottomk, quantile, histogram_quantile and element-wise functions, runs
  2,000 kernel-heavy random queries through both, and feeds 200,000 random
  vectors (NaN, ±Inf, ties, float noise, odd `le` values) to both kernel
  sets directly.
- **Review regressions.** A review found and fixed these, each with a test
  that fails without the fix: `.` in regular expressions did not match a
  newline; hexadecimal literals (`0x1f`) did not parse and `010` was not
  octal; durations beyond int64 milliseconds wrapped around; rate's zero
  point was applied before the extrapolation threshold (Prometheus 2
  order), extrapolating up to 1.1 intervals instead of half of one for a
  counter that starts inside the window with a small value;
  `histogram_quantile` lacked the 1e-12 float-noise tolerance;
  `topk(NaN, …)` returned nothing instead of Prometheus's error;
  `bool` with `group_left(__name__)` kept a metric name; the many-to-many
  error lacked Prometheus's "found duplicate series" detail; a range query
  near the ends of int64 overflowed into an endless loop (a single HTTP
  request could exhaust memory); bad `query_range` parameters were 422
  instead of 400 and NaN/Inf times were accepted; text writes accepted
  duplicate label names; one oversized batch marked the database broken;
  and a head larger than one 64 MiB WAL record (from roughly 5,000 series
  at a 15 s scrape) made every checkpoint fail and broke the database.
- **Fuzzing.** The chunk decoder (anything that decodes must re-encode to
  the same samples), the WAL reader (the records read are exactly the
  prefix before the reported offset) and the parser (the printed form
  parses back to the same text).
- **Planted bugs.** `scripts/mutants.sh` applies twelve one-line bugs and
  checks that the tests fail for each.
