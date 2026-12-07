# Brinewell

Brinewell is a single-node time-series database in Go, using only the standard library: a checksummed write-ahead log, an in-memory head block, Gorilla-compressed on-disk blocks with an inverted index, levelled compaction, and a substantial subset of PromQL behind a Prometheus-compatible HTTP API.

**[Open the live demo](https://videogameoutlaw.github.io/brinewell/)**

![The browser page: a PromQL query drawn as a chart over a salt marsh at dusk, the result table, and a Gorilla chunk shown bit by bit](docs/screenshot.png)

> Built by Claude Opus 5.5, published as an experiment.

It is for study. It is not distributed, has no authentication, and has never held production data.

## Features

- **Write-ahead log.** Segments of length-prefixed records, each with a CRC-32C over length and payload. A commit is one write and one fsync. Replay stops at the first damaged frame and truncates there, so what survives is always a prefix of what was written: if a record in the middle of the log is damaged, the acknowledged batches after it are lost too.
- **Head block.** Series in memory with Gorilla chunks of 120 samples, a postings index built as series arrive, and all-or-nothing batch commits.
- **Blocks.** Immutable directories per time range: Gorilla chunks with checksums, a symbol table, series with chunk references, and postings lists (label name/value to sorted series IDs, delta-encoded). Written to a temporary directory and renamed into place.
- **Compaction, retention, deletes.** Head cuts at 1.5 block ranges, levelled merges into windows 3x wider (2 h, 6 h, 18 h by default), retention by whole blocks, and tombstone deletes that queries respect at once and compaction makes physical.
- **Gorilla compression from the paper.** Delta-of-delta timestamps with the paper's four buckets and XOR-coded floats with leading/trailing-zero windows, bit for bit as specified (see [docs/FORMAT.md](docs/FORMAT.md)).
- **PromQL subset.** Instant and range selectors with `=`, `!=`, `=~`, `!~` (regular expressions fully anchored), `offset`, `@` with `start()`/`end()`; `rate`, `irate`, `increase`, `delta` with Prometheus's extrapolation; `avg/sum/min/max/count/last/present/stddev/stdvar/quantile_over_time`; `sum`, `avg`, `min`, `max`, `count`, `topk`, `bottomk`, `quantile` with `by`/`without`; arithmetic, comparison (filter and `bool`) and set operators with `on`/`ignoring` and `group_left`/`group_right`; `histogram_quantile` over classic buckets; `abs`, `ceil`, `floor`, `sqrt`, `clamp*`, `time`, `vector`, `scalar`; 5-minute lookback and staleness markers.
- **HTTP API.** `/api/v1/query`, `/api/v1/query_range`, `/api/v1/series`, `/api/v1/labels`, `/api/v1/label/<name>/values` with Prometheus's JSON shapes, and two write endpoints.
- **Browser page.** The engine compiled to WebAssembly with four hours of synthetic data: type PromQL, see a chart and a table, and inspect a chunk's bit stream field by field.

## How it works

**Commit.** A batch is validated first (labels present, timestamps strictly increasing per series, not older than the head), then written as one series record and one samples record in a single write, then fsynced, and only then applied to the head. A batch whose record would exceed the 64 MiB record limit is refused before anything is written. If the log write itself fails, the database refuses further writes until it is reopened.

**Gorilla.** A chunk stores the first timestamp and value raw. Each later timestamp is coded as D, the change in the gap between samples: `0` when the gap is unchanged, otherwise a 2 to 4 bit prefix and a 7, 9, 12 or 32 bit two's-complement field. Each later value is XORed with the previous one: identical values cost one bit; otherwise the meaningful bits are stored either inside the previous window of leading and trailing zeros (`10` + bits) or with a new window (`11` + 5-bit leading-zero count + 6-bit length + bits). The leading-zero count is capped at 31 because the field is 5 bits wide.

**Postings.** Each matcher selects the union of the postings lists of the label values it matches; the unions are intersected with a linear merge of sorted lists. A matcher that also matches the empty string (`job!="x"`) must keep series without the label, so it subtracts the postings of the values it rejects instead.

**Compaction.** Old head data is written as level-1 blocks; the log is then rewritten as a checkpoint of what is left in the head and older segments are deleted. Blocks of level L in a finished window three times wider are merged into one level L+1 block, after which the sources are removed. If a crash leaves both the merged block and its sources, the sources are deleted on open.

**Query evaluation.** A range query is evaluated for all steps at once. Each selector reads its series once for the whole range and walks a cursor per series across the steps: the newest sample in `(t - 5m, t]` for instant selectors (hidden if it is a staleness marker), a sliding `(t - range, t]` window for range selectors. `rate` follows Prometheus 3's `extrapolatedRate`: counter resets are added back, the increase is extrapolated to the window edges when the gap is less than 1.1 average intervals and by half an interval otherwise, and then cut short at the counter's zero point, so a counter is never extrapolated below zero.

More detail is in [docs/DESIGN.md](docs/DESIGN.md).

## Usage

```sh
go build -o brinewell ./cmd/brinewell
./brinewell serve -dir data -listen 127.0.0.1:9090 -retention 360h

# Write: text lines "series value [timestamp_ms]" or a JSON body.
printf 'http_requests_total{job="api"} 42\n' | curl --data-binary @- http://127.0.0.1:9090/api/v1/write
curl -H 'Content-Type: application/json' --data '{"timeseries":[{"labels":{"__name__":"up","job":"api"},"samples":[[1700000000000,1]]}]}' \
  http://127.0.0.1:9090/api/v1/write/json

curl -g 'http://127.0.0.1:9090/api/v1/query?query=sum(rate(http_requests_total[5m]))'   # -g: keep curl from reading [5m] as a URL range
curl 'http://127.0.0.1:9090/api/v1/query_range?query=up&start=1700000000&end=1700003600&step=60'

./brinewell bench -series 200 -hours 6          # the numbers below
```

The page: `./scripts/build-web.sh`, then serve `web/dist` with any static file server.

### Prometheus API compatibility

The API follows Prometheus's shapes closely enough that Grafana's Prometheus data source should be able to query it; this was not tried with a real Grafana. Compatible: `query` and `query_range` (times as Unix seconds or RFC 3339, step as seconds or a duration), `series` with `match[]`, `labels`, `label/<name>/values`, the `{"status","data"}` envelope with `resultType` `vector`, `matrix` and `scalar`, values as strings with `NaN`/`+Inf`, and `bad_data`/`execution` error types. Not compatible: remote write is not the protobuf/snappy protocol (it is the JSON shape `{"timeseries":[{"labels":{},"samples":[[t_ms, v]]}]}`), there are no metadata, rules, alerts, targets or exemplar endpoints, `labels` and `label values` ignore `match[]` and time bounds, and query timeouts and limits other than 11,000 steps are not implemented.

## Testing

```sh
gofmt -l . && go vet ./...
go test ./...                     # unit, known-value, crash and differential tests
go test -race -short ./...
./scripts/fuzz.sh 20s             # FuzzDecode, FuzzReader, FuzzParse
./scripts/mutants.sh              # planted bugs must make tests fail
cd e2e && npm install && npx playwright test   # after ./scripts/build-web.sh
```

What the tests check:

- **Crash safety.** A fake filesystem counts every byte written and every create, rename and remove, and cuts the power after any number of them (the write in progress lands partially). After the cut, unsynced bytes are kept, dropped or scrambled. A workload with commits, head cuts, checkpoints and a level-2 compaction is crashed at every one of its 4,469 units of work in all three modes (13,410 runs); each time the database must open, contain exactly the acknowledged batches (or those plus the one in flight), and accept new writes and compaction. The WAL alone is checked the same way.
- **Differential testing.** A naive evaluator in `ref` keeps all data in plain slices and evaluates every step of a range query separately by scanning each series from the start. 1,500 random range queries over a random workload (counters with resets, gauges, histograms, jittered scrapes, targets vanishing with staleness markers, a delete, a restart, compactions) must give bit-identical results from both. In the last run 1,102 returned data and 307 failed with the same error in both (mostly many-to-many matching and duplicate label sets, which the generator produces on purpose). The reference has its own range functions and simple aggregations. For the per-step kernels (binary operators with vector matching, topk/bottomk/quantile, histogram_quantile, element-wise functions) the tests plug in independent implementations written from Prometheus's semantics: 2,000 more random queries aimed at those kernels (on/ignoring, group_left/right with extra labels, filters and `bool`, odd `k` and φ, broken bucket sets) must match, and 200,000 random vectors with NaN, ±Inf, ties and float noise are fed to both kernel sets directly.
- **Known values.** The paper's example (field kinds and widths), every delta-of-delta bucket edge, NaN payloads and negative zero; `rate`/`increase` on the counters from Prometheus's `functions.test`; staleness, lookback edges, `offset` and `@`; aggregation and vector matching including group_left/right and the error cases; histogram quantiles computed by hand; anchored regular expressions.
- **Fuzzing.** The chunk decoder (anything it accepts re-encodes to the same samples), the WAL reader (records read are exactly the prefix before the reported offset), the parser (printed form re-parses to the same text).
- **Review regressions.** Each bug found in a later review (listed in docs/DESIGN.md) has a test that fails without its fix.
- **Planted bugs.** 12 of 12 caught: Gorilla leading-zero cap removed, a delta-of-delta bucket off by one, rate threshold 1.0 instead of 1.1, counters extrapolated below zero, regular expressions not anchored, compaction dropping each series' last sample, postings intersection skipping an element, WAL checksum ignored, head tombstones ignored, level compaction over a window the head still writes to, staleness markers ignored, range windows closed on the left.
- **Browser.** Playwright at 375 and 1024 pixels with Verdana forced: no sideways overflow, no clipped controls, the chart drawn, the table and bit stream filled, queries, a parse error, the example buttons and field decoding.

## Measured results

`brinewell bench -series 200 -hours 6` on a shared Intel Xeon E5-1680 v2 Mac (GOMAXPROCS=3, other jobs running), so treat timings as rough. Each workload is 200 series scraped every 15 s for 6 hours (288,000 samples) into a real directory; bytes are measured on the blocks after compaction.

| Workload | Ingest, no fsync | Ingest, fsync per scrape | Bytes/sample, chunks | Bytes/sample incl. index |
|---|---|---|---|---|
| counters, up to 1 s scrape jitter | 373,582/s | 19,079/s | 3.86 | 4.04 |
| gauges, up to 1 s jitter | 399,204/s | 19,197/s | 3.95 | 4.13 |
| histogram buckets (12 per histogram), up to 1 s jitter | 395,932/s | 19,276/s | 3.93 | 4.09 |
| counters, perfectly regular scrapes | 386,578/s | 19,195/s | 2.17 | 2.34 |
| gauges, regular | 437,368/s | 19,302/s | 2.27 | 2.45 |
| histogram buckets, regular | 423,663/s | 19,475/s | 2.24 | 2.39 |

Raw samples take 16 bytes. Random jitter of up to 1 s puts most timestamp deltas-of-delta in the 16-bit bucket, which is why jittered data costs about 1.7 bytes more per sample. Prometheus reports about 1.3 bytes per sample on real scrapes, whose values change less randomly than these synthetic ones.

Dashboard queries over the counter workload (median of 7):

| Query | Range, step | Time |
|---|---|---|
| `sum(rate(http_requests_total[5m]))` | 1 h, 15 s | 14.6 ms |
| `sum by (instance) (rate(http_requests_total[5m]))` | 6 h, 60 s | 68.9 ms |
| `topk(5, rate(http_requests_total[5m]))` | 1 h, 15 s | 32.7 ms |
| `rate(http_requests_total{instance=~"1.*"}[1m])` | 1 h, 15 s | 10.4 ms |

Other numbers: full `go test ./...` 19 s; fuzzing for 15 s per target without failures, at about 62,000 (chunk), 80,000 (WAL) and 35,000 (parser) executions per second in one run (these vary several-fold with machine load); the WebAssembly module is 6.0 MB uncompressed.

## Limitations

- Floating-point results are the same on amd64 and arm64: wherever a product feeds an addition or subtraction (variance, quantile interpolation), it is rounded with an explicit `float64()` conversion, which the Go spec defines as blocking fused multiply-add. CI runs the differential tests on both architectures.
- Single node, single process, no replication, no authentication, no TLS. Do not expose the server to a network you do not trust.
- Out-of-order samples are rejected; samples older than the newest block cannot be written.
- Blocks are read fully into memory when opened (no mmap, no chunk cache), and the head checkpoint rewrites the whole head into the log at every cut. This keeps the code simple and limits the data size to what fits in memory.
- Deletes are not atomic across the head and blocks: a crash during a delete can leave it applied to some of them.
- The crash model treats creates, renames and removes as atomic and durable when they return; real filesystems need a directory fsync for that, which the OS implementation does after renames but not after creates or removes.
- PromQL gaps: no quoted (UTF-8) label or metric names as in Prometheus 3, keywords and aggregation names are case-sensitive, no subqueries, native histograms, `label_replace`/`label_join`, `absent`, `predict_linear`, `holt_winters`, `count_values`, `group`, `stddev`/`stdvar` as aggregations, `sort`, `timestamp`, `@` with expressions, or string results. Results are always sorted by labels.
- Some float details differ from Prometheus: the metric name is dropped immediately (Prometheus 2 behaviour; Prometheus 3 delays it), and `sum`, `avg` and `*_over_time` add plainly without Kahan compensation, so the last bits can differ from Prometheus (and `avg` of values near the float64 maximum overflows to `+Inf` where Prometheus switches to an incremental mean). `topk`/`bottomk` break ties by label order. No `promtool` or Prometheus binary was available to compare against, so compatibility rests on the documented semantics and the cases taken from Prometheus's tests.
- The page needs WebAssembly and downloads a 6.0 MB module.

## License

MIT. See [LICENSE](LICENSE).
