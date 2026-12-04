# On-disk formats

All integers are little endian unless noted. `uvarint` and `varint` are Go's
`encoding/binary` variable-length encodings. Checksums are CRC-32C
(Castagnoli). A database directory looks like this:

```
data/
  wal/00000001 00000002 ...            write-ahead log segments
  blocks/b-<mint>-<maxt>-<level>/      one immutable block each
    meta.json  index  chunks  tombstones
```

Block directory names carry the block's time range as 16 hex digits each
(the int64 with its sign bit flipped, so names sort by time) and its level.

## Write-ahead log

A segment is a sequence of frames:

| Field   | Size        | Meaning                                          |
|---------|-------------|--------------------------------------------------|
| length  | 4 bytes     | payload length, 1 .. 64 MiB                       |
| crc     | 4 bytes     | CRC-32C over the 4 length bytes and the payload   |
| payload | length      | one record                                        |

Replay stops at the first frame that is short, has an impossible length or
fails its checksum. That segment is truncated at the end of the last good
frame and every later segment is deleted, so the log that survives is a
prefix of what was written.

Record payloads start with a type byte:

- `1` series: `uvarint n`, then n times `uvarint ref`, `uvarint labelCount`,
  and per label `uvarint len, name bytes, uvarint len, value bytes`.
- `2` samples: `uvarint n`, then n times `uvarint ref`, `varint t_ms`,
  `8 bytes IEEE 754 value`.
- `3` tombstones: `uvarint n`, then n times `uvarint ref`, `varint mint`,
  `varint maxt` (inclusive).

A commit writes one series record (if the batch created series) and one
samples record in a single write followed by one fsync. After a head cut,
a new segment is started with a checkpoint (series, samples and
tombstones for everything still in the head) and older segments are
removed. Replay skips samples older than the newest block's end and
samples not newer than the series' last sample, so a checkpoint that
repeats data already in older segments is harmless.

## Chunks (Gorilla)

A chunk is a 2-byte big-endian sample count followed by a bit stream,
written most significant bit first and zero-padded to a byte:

```
t0  64 bits   first timestamp (ms, two's complement)
v0  64 bits   first value, raw IEEE 754 bits
then for every further sample:
  timestamp: D = (t - t_prev) - (t_prev - t_prev2), with t_prev - t_prev2 = 0
             for the second sample
    '0'                     D = 0
    '10'   + 7 bits         D in [-63, 64]
    '110'  + 9 bits         D in [-255, 256]
    '1110' + 12 bits        D in [-2047, 2048]
    '1111' + 32 bits        anything else that fits int32
  value: X = bits(v) XOR bits(v_prev)
    '0'                     X = 0
    '10' + m bits           X fits the previous window: at least as many
                            leading and trailing zeros; m = 64 - L - T of
                            that window
    '11' + 5 bits L + 6 bits m + m bits
                            a new window; L is capped at 31, m = 64 is
                            written as 0
```

The n-bit fields of D are two's complement, read back as in the paper's
reference: a value above 2^(n-1) has 2^n subtracted. If a timestamp's
delta-of-delta does not fit in 32 bits, or 65535 samples are reached, the
writer starts a new chunk. The engine closes chunks at 120 samples.

## chunks file

`"BWC1"`, then for every chunk its bytes followed by a 4-byte CRC-32C of
those bytes. The index refers to chunks by offset and length.

## index file

```
"BWI1"
symbols:  uvarint n, then n strings (uvarint len + bytes), sorted
series:   uvarint n, then for each series (sorted by labels; its position
          is its ID inside the block):
            uvarint labelCount, then per label uvarint nameSym, uvarint valueSym
            uvarint chunkCount, then per chunk
              varint mint, uvarint maxt-mint, uvarint offset, uvarint length
postings: uvarint n, then for each (name, value) pair, sorted by symbol IDs:
            uvarint nameSym, uvarint valueSym, uvarint count,
            count delta-encoded uvarint series IDs
crc:      4 bytes CRC-32C of everything above
```

## tombstones file

`"BWT1"`, `uvarint n`, then n times `uvarint seriesID`, `varint mint`,
`varint maxt`, then a CRC-32C of everything before it. It is replaced by
writing `tombstones.tmp`, syncing, and renaming.

## meta.json

```json
{"id": "...", "minTime": 0, "maxTime": 7200000, "level": 1,
 "sources": ["ids of compacted blocks"], "numSeries": 0,
 "numSamples": 0, "numChunks": 0}
```

`maxTime` is exclusive. A block is written into `<id>.tmp/`, every file is
synced, and the directory is renamed into place. Leftover `.tmp`
directories are deleted on open. If a block lists sources that still
exist (a crash between the rename and the deletion of the sources), the
sources are deleted on open.
