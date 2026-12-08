# Usage stats per client API key

Persistent usage counters per client API key, model, provider and reasoning effort, with a small
read-only API for dashboards: KPI totals, time series and a leaderboard with estimated cost and a
weighted quota share.

It is on by default. Counters live in one bbolt file (`<auth-dir>/usage-stats.db`), so they survive
restarts. Request handling never waits for it: a record only updates memory, and a failure is logged
and dropped.

## How it works

```
usage record ──> normalize ──> pending (memory, 5m cells) ──flush every 10s──> usage-stats.db
                 key id, model,                                (one short write:   5m / 1h / 1d
                 provider, effort,                              add deltas, close)  buckets
                 canonical tokens
API read ──> open read-only (250ms) ──> scan time range + merge this process's pending ──> 15s cache
```

- **Key id.** A client key is stored as `key-` + the first 8 hex digits of its sha256. Requests without
  a client key are `no-key`. Labels are resolved **at query time**, so adding or renaming one never
  splits history: a key's `access.api-key-names` display name, else its `access.api-key-labels`
  label. A raw key is never stored, logged or returned.
- **Dimensions.** Model (`unknown` when empty), provider (`unknown`), effort (the record's reasoning
  effort, else the request's, else `unset`; lower case).
- **Counters** per bucket: `requests`, `failed`, `input_tokens` (uncached input), `cache_read_tokens`,
  `cache_write_tokens`, `output_tokens` (includes reasoning), `reasoning_tokens`, `unclassified_tokens`,
  `total_tokens`. Tokens come from the canonical token breakdown (`EnsureTokenBreakdownForProvider`); an
  executor-supplied breakdown is kept. A request counts as failed when the record says so or its
  upstream status is 400 or above.
- **Buckets** are UTC-aligned 5 minutes, 1 hour and 1 day. Memory holds 5m cells only; each flush adds
  them and their 1h and 1d parents in one transaction, so the three levels always agree.
- **Sharing the file.** Every flush and read opens the file, runs one transaction and closes it. Flushes
  add deltas instead of overwriting, so two instances (blue/green) and the backfill importer can use the
  same file at once. A flush that cannot open the file keeps its deltas and retries on the next tick.
  Pending memory is capped: past the cap an early flush is requested, and past a hard cap new cells are
  dropped (and the drop count is logged) instead of blocking. The hard cap also counts the cells a
  running flush holds, so repeated failed flushes never grow memory past it.
- **Shutdown.** On graceful shutdown the usage manager delivers its queue first, then pending counters
  are flushed. Shutdown waits for a flush already running and retries failed writes, all within one
  5-second deadline (or the caller's deadline when earlier) that also bounds each wait for the file;
  then it logs how many counter cells were lost. Setting `enabled: false` stops new ingestion at once,
  but usage already accepted is still written to the previous store (on the next tick or at shutdown).
- **Retention.** Each level is pruned at most once an hour (defaults: 5m 7d, 1h 90d, 1d 400d).

Cost is **not** stored. It is computed at query time from the price table, so price changes apply to
history too. Every cost figure is an estimate (`"estimate": true`).

## Configuration

```yaml
usage-stats:
  enabled: true              # default true
  path: ""                   # default <auth-dir>/usage-stats.db
  flush-interval: 10s        # 1s .. 1h
  retention:                 # 0 keeps forever
    five-minute: 168h
    hourly: 2160h
    daily: 9600h
  weights:                   # weighted quota share; defaults mirror api-key-budgets
    input: 1
    output: 1
    cache-write: 1
    cache-read: 0.1
  prices:                    # USD per 1M tokens; first matching pattern wins; * wildcard
    - model: "claude-*-sonnet-*"
      input: 3
      output: 15
      cache-write: 3.75
      cache-read: 0.3
```

- Prices match the model as written or without its first `prefix/` segment, case-insensitively.
  Unclassified tokens are priced at the input price. Models without a price are listed in
  `unpriced_models` and their tokens in `unpriced_tokens`.
- Weighted tokens = input x w.input + output x w.output + cache-write x w.cache-write + cache-read x
  w.cache-read + unclassified (weight 1, as in budgets).
- Changes to prices, weights, labels and retention apply on hot reload without a restart. Usage stats
  are disabled in Home mode.

## Key names

`access.api-key-names` gives a client key a human display name without touching access policy:

```yaml
access:
  api-key-names:
    key-0a1b2c3d: "build box"   # key id -> name
```

- The map key is the key id above, so the config never needs the key value for a name.
- A name is 1 to 64 characters, with no leading or trailing whitespace and no control characters.
- An id whose key is no longer in `access.api-keys` is ignored, so removing a key never breaks the
  config.
- Names are display only. `access.api-key-labels` stays the identity used by
  `api-key-auth-allowlist` and `api-key-budgets`, and renaming a key never changes what it may
  access. In responses the name replaces the label; the `keys` filter accepts the id, the label or
  the name.
- Set, rename and clear through the v8 config API (management key required):
  `PATCH /v8/management/config/access/api-key-names` with `{"key-0a1b2c3d": "build box"}`,
  `GET` the same path to read all names, and
  `DELETE /v8/management/config/access/api-key-names/key-0a1b2c3d` to clear one.

## API

All endpoints are `GET`, under `/v8/management/observability/usage/stats`, and need the management key.
Responses carry `Cache-Control: private, max-age=15` and are cached server-side for 15s per normalized
query.

Common parameters:

| Parameter | Meaning |
|-----------|---------|
| `from`, `to` | RFC3339 or unix seconds. Default `to` = now, `from` = `to` - 24h. `to` is exclusive; at most 400 days. |
| `keys` | Comma-separated key ids. A label is accepted and resolved to its id. |
| `models`, `providers`, `efforts` | Comma-separated exact values. Empty = all. |
| `granularity` | `5m`, `1h`, `1d` or `auto` (default: up to 48h -> 5m, up to 31d -> 1h, else 1d). When the level's bucket holding `from` starts before that level's retention cutoff, the next coarser level is used; the response names the level used. |

Edges are exact at 5-minute precision: the range is read as `[floor_5m(from), ceil_5m(to))`, and a
coarse bucket is only used where it lies wholly inside that range (partial hours and days are read from
finer levels). Expired buckets are never read as if complete: where an edge would need 5m buckets that
retention already removed, the range is rounded out to the hour (or to whole days if hours have expired
too), on either side. Every response carries `effective: {from, to}`, the range its numbers actually
cover. KPI windows and the leaderboard's previous window use the same rule.

### `GET /summary`

Totals for the range, fixed KPI windows and the dimension values seen in the range (filters are not
applied to `dimensions`, so they can feed filter pickers).

- `windows.today` is UTC midnight to now; `7d` and `30d` are the last 7 and 30 UTC days including today.
  Windows ignore `from`/`to` but apply the filters.
- `coverage.since` is the earliest stored bucket, `coverage.live_since` the first live flush, and
  `coverage.import_until` the last backfill's `until`.

### `GET /timeseries`

`group_by=key|model|provider|effort|none`, `metric=total_tokens|est_cost_usd|requests|weighted_tokens`,
`top=1..25` (default 10). Buckets are dense (missing = 0); series are sorted by total, descending, and
series beyond `top` are merged into `other`. More than 2000 buckets is a 400.

### `GET /leaderboard`

`group_by=key|model|provider|effort`, `sort=total_tokens|est_cost_usd|requests|weighted_tokens`,
`limit=1..500` (default 50). Each row has the totals plus:

- `share_tokens`, `share_cost`, `share_weighted`: the row's share of the range totals.
- `previous`: total tokens and cost in the same-length window just before `from`; `change_pct` is the
  token change, `null` when the previous value is 0.
- `last_24h_tokens` (`[to-24h, to)`) and `baseline_7d_daily_avg_tokens` (`[to-8d, to-24h)` / 7), the
  inputs for a spike check.
- `budget` (keys with an api-key-budgets rule only, else `null`): the rule with the highest used share
  in its current window, as this instance counts it.

### Errors

| Status | When |
|--------|------|
| 400 `{"error": "..."}` | Bad parameters. |
| 503 | Usage stats are disabled, or the file stayed locked for 250ms and no cached response exists (with `Retry-After: 2`). With a cached response, the last one is served instead. |

## Backfill

Import history from a JSONL file of raw usage events (one object per line):

```json
{"ts":"2026-12-01T10:00:00Z","key_id":"key-1a2b3c4d","model":"model-a","provider":"claude","executor_type":"ClaudeExecutor","reasoning_effort":"high","failed":false,"input_tokens":1200,"output_tokens":300,"reasoning_tokens":0,"cached_tokens":0,"cache_read_tokens":0,"cache_creation_tokens":0,"total_tokens":1500}
```

```bash
cli-proxy-api --config config.yaml \
  --usage-stats-import events.jsonl \
  --usage-stats-import-until 2026-12-01T11:00:00Z
```

- `key_id` is used as is (a `key-xxxxxxxx` id, `no-key`, or for example `unknown-xxxxxx` for keys no
  longer configured). It must match `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`; other lines are invalid.
- Token counts must be JSON integers that fit in int64; a fraction, exponent or overflow makes the line
  invalid.
- Each line goes through the same normalization as live usage (token breakdown rebuilt from the raw
  fields for the provider and executor type, same fallbacks).
- **Replace semantics.** Let T be `until` (RFC3339, aligned to 5 minutes with no fractional seconds,
  required, within the 5m retention) and F the UTC midnight at or before the earliest valid event. One transaction removes the
  5m buckets of `[floor_day(T), T)` from their 1h and 1d parents and deletes them, deletes every bucket
  in `[F, floor_day(T))`, and stores `import_until = T`. Then the file's events in `[F, T)` are added in
  chunks of about 5000 lines; events at or after T are skipped. Running the same import again gives the
  same result.
- After an import, live usage whose request started before `import_until` (a stream that straddled T)
  is dropped, so nothing is counted twice. Queries apply the same rule to not-yet-flushed usage, reading
  `import_until` in the same transaction, so an import by another process is not double-counted.
- Pick T after a deploy has fully settled, for example now - 10 minutes, floored to 5 minutes.
- The last output line is the summary:
  `{"read":N,"imported":N,"skipped_after_until":N,"invalid":N,"from":"F","until":"T"}`, with
  `imported = read - skipped_after_until - invalid`.
- It can run while the gateway runs.
