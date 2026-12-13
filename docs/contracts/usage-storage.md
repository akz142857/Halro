# Usage storage and retention

Halro treats the Ledger WAL as the accounting authority. The live aggregate,
bbolt checkpoint, and Parquet files are rebuildable derivatives. Budget
admission and recovery never depend on Parquet.

Live aggregation uses a bounded, non-blocking derivative queue. Saturation
never delays a committed Ledger append: it raises a lag marker and drops the
notification, then replays from the aggregate watermark before checkpoint or
Parquet publication. Queue depth, dropped notifications, and lag state are
exported as metrics.

## Files

```text
data/
├── ledger/ledger.wal
├── usage/manifest.json
└── usage/date=YYYY-MM-DD/usage-<min-sequence>-<max-sequence>.parquet
```

Each Parquet row represents one settled Provider attempt. It contains stable
request/attempt/event IDs, Project/Key/Route/Provider/model IDs, token and
micro-USD totals, UTC timestamps, outcome/error class, latency, retry count,
and fallback count. Prompt, response, credentials, authorization headers, and
provider keys are not part of the schema.

Publishing uses temporary file creation, file `fsync`, atomic rename,
directory `fsync`, and then an atomic manifest commit. The manifest records
the schema version, exported Ledger sequence, per-file SHA-256, row count,
token totals, and cost totals. A crash before manifest commit can leave an
orphan file; the next compaction validates and adopts an identical orphan.

Usage schema 9 adds `provider_cache_write_long_input_tokens`, the long-lived
subset of `provider_cache_write_input_tokens`. Schema 3–8 partitions remain
readable and return zero for the new counter.

Usage schema 10 adds `estimated_output_tokens` for the estimated subset of
an otherwise provider-reported output count and `video_seconds` for
duration-based asynchronous video. Earlier partitions read both columns as
zero. Video seconds are separate from token totals. Schema 11 adds
`estimated_input_tokens` for estimates alongside reported input or output.

## Token and cost estimates

A metered reservation records the prepared input and output counts and a
price snapshot. The settled attempt records the charge at those frozen
rates. Adding the reservation to the settled cost would count it twice.

For OpenAI-compatible Chat and Responses, Gemini and Bedrock, an absent or null counter
is missing evidence. An explicit zero is a measurement. When a total and
one side are present and consistent, subtraction recovers the other side.
When only a positive total is available, the gateway uses the local prompt
estimate and output limit to split that total, preserving observed cache and
reasoning subsets. The split is estimated. An embedding has only input,
so its total determines the input directly. For generation, any positive
gap between the reported total and the observed components is allocated
once and priced as an estimate. A reported reasoning count is a lower
bound on output. Conflicting counts make the charge an estimate.

Chat limits apply per candidate. Reservation and the fallback upper bound
multiply output by the number of candidates, counting the prompt once.
For synchronous and batch generation, only the unreported portion of
input is assigned to the most expensive applicable input tier. Reported
cache reads and writes retain their own rates.

Anthropic input excludes cache reads and writes. Either side can be
missing independently. A Gemini embedding array issues one upstream
request per item. After partial execution Halro retains a local estimate
for the successful prefix and any ambiguous last item, stops automatic
retry and excludes undispatched items.

If no usable total is available, local estimates fill only missing counts.
Streams use observed output to limit that estimate when available. Batch
items use their own prepared counts. Definitively rejected work gets no
additional estimate. Text length is a proxy for token count, so the estimate
can differ from a provider tokenizer, especially for code and non-ASCII text.

For a fully estimated attempt, `token_usage_source=gateway_estimated`
marks both token totals as estimates. For mixed attempts, the
`estimated_input_tokens` and `estimated_output_tokens` fields identify
the estimated subsets. Rollups include both kinds. Their
`estimated_cost_micros_usd` sums the full known charge of each attempt
flagged `cost_estimated`, including attempts with uncertain pricing terms.
That sum is already part of `cost_micros_usd`. Unknown charges are counted
separately. The console can display one micro-USD as `$0.000001`.

The [arithmetic model](../review/261213/usage-estimates.smt2) checks
subtraction, preservation of total tokens and the gap calculation. It makes
no assumptions about how accurately a provider reports its usage.

## The console checkpoint

The aggregate the console reads is checkpointed into `metadata.db` so a restart
replays only the tail of the WAL rather than all of it. It is stored as a head
plus a series of immutable record segments:

- the **head** (`meta/usage_checkpoint`) carries the watermark, the window's
  floor, the totals and histograms, the requests still in flight, the dedup
  window, and an index of the segments — nothing in it grows with the number of
  records held;
- each **segment** (`usage_checkpoint_segments`, keyed by a big-endian id) holds
  a contiguous run of attempts and request summaries in ledger order, and is
  never rewritten once sealed.

A checkpoint round writes the head, the segments it adds or replaces, the
segments the window has trimmed past, and the daily-rollup increment **in one
bbolt transaction**. A head that committed without its segments would name
records nobody can read, and a checkpoint that advanced without its increment
would leave the rollup describing a prefix of the WAL nobody can name.

A round rewrites the head and at most one open segment, so its cost follows what
arrived since the previous round rather than what the window holds. Restore
reads segments one at a time, refuses any checkpoint it cannot fully read — a
missing segment, a segment that disagrees with the head, records out of ledger
order — and drops records below the stored floor, which is what lets a partially
trimmed segment stay untouched until it can be deleted whole.

Both derivatives are cleared together whenever either is unusable; the Ledger
rebuilds them.

## Operations

Run these while the server is stopped. The commands acquire the same exclusive
data-directory lock as the server.

```text
halro usage compact --config ./config.yaml
halro usage verify --config ./config.yaml
halro usage prune --config ./config.yaml
halro usage prune --config ./config.yaml --before 2026-05-01
```

`compact` replays the Ledger, writes only attempts newer than the manifest
watermark, and immediately reconciles Event IDs against the Ledger view.
`verify` checks safe manifest paths, SHA-256, schema version, duplicate Event
IDs, row counts, sequence bounds, cost, and tokens. It prints a JSON
Ledger-to-Parquet reconciliation report; successful output has `missing`,
`duplicates`, and `extra` equal to zero. Any mismatch fails the command.

`prune` is deliberately explicit. Without `--before`, it uses
`usage.retention_days` (default 90). It commits a manifest excluding expired
partitions before unlinking those files. It does not delete the Ledger WAL;
WAL segment deletion remains disabled until segment rotation, backup pins, and
full cross-layer retention proofs are implemented.

## DuckDB examples

DuckDB is optional and is not linked into the Halro binary.

```sql
SELECT provider_id, provider_model,
       sum(cost_micros_usd) / 1000000.0 AS cost_usd
FROM read_parquet('data/usage/date=*/usage-*.parquet', hive_partitioning=true)
GROUP BY 1, 2
ORDER BY cost_usd DESC
LIMIT 20;
```

```sql
SELECT project_id, key_id,
       sum(provider_input_tokens + provider_output_tokens) AS tokens
FROM read_parquet('data/usage/date=*/usage-*.parquet', hive_partitioning=true)
WHERE completed_at_utc >= now() - INTERVAL 7 DAY
GROUP BY 1, 2
ORDER BY tokens DESC;
```

```sql
SELECT date_trunc('hour', completed_at_utc) AS hour,
       count(*) AS attempts,
       count(*) FILTER (WHERE status <> 'success')::DOUBLE / count(*) AS error_rate,
       avg(latency_millis) AS average_latency_ms
FROM read_parquet('data/usage/date=*/usage-*.parquet', hive_partitioning=true)
GROUP BY 1
ORDER BY 1;
```

### Request recovery

Each request retains its project, key, model, period and optional Run until
its last reservation settles and the request closes. Only a started attempt
can carry a charge. A pre-dispatch failure may release a lease at zero.
Concurrent terminal operations on one request are serialized through
local apply. A repeated start, settlement or close fails before append.

On startup, recovery settles interrupted attempts and then closes ordinary
requests without pending leases, including a request interrupted between
settlement and finalization. Asynchronous jobs retained for polling keep
their leases. A started legacy attempt without a price snapshot falls back
to the reserved amount as an estimate. A recorded settlement is never
repriced during this process.

Ledger state snapshot version 3 stores these request identities and pending
counts. The first startup with an older snapshot rebuilds state from the
authenticated Ledger. The WAL format is unchanged. This does not repair
arbitrary malformed records or reconcile historical estimates against
external provider invoices.

[Settlement model](../review/261213/settlement.smt2) checks the local
transition rules and arithmetic bounds with one writer, fresh attempt IDs,
a valid initial prefix and ordered local apply. It does not model physical
storage faults, adapter behavior or upstream invoices.
