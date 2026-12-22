---
title: Load shedding
---

# Load shedding

When a `backend_pool` running vLLM is genuinely saturated, load shedding delays and then rejects
lower-priority callers so higher-priority ones keep flowing. It reads the engine's own metrics
rather than estimating load, and is opt-in: with no `load_shedding` block nothing changes.

## Configuration

```yaml
auth:
  mode: oauth2            # classes match on the authenticated identity

load_shedding:
  enabled: true
  signal:
    kv_cache_perc: true   # compare vllm:kv_cache_usage_perc to class thresholds
    max_waiting: 8        # pool-wide hard trip: >= 8 capacity-waiting requests blocks every class
  refresh: 3s             # scrape cadence
  delay_max: 2s           # a delayed request waits at most this long, then gets a 503
  release_margin: 10      # hysteresis, in percentage points
  classes:                # ordered, first match wins
    - name: bulk
      match: { groups: [free, trial] }
      delay_at: 70        # kv-cache %
      block_at: 85
    - name: standard
      match: { groups: [standard] }
      delay_at: 85
      block_at: 95
```

A `backend_pools[].load_shedding` block with the same schema replaces the global block entirely for
that pool (set `enabled: false` to exempt a pool). `refresh` is global: the collector runs one loop
at the smallest enabled refresh.

Keep `release_margin` smaller than the smallest class `delay_at`: otherwise `delay_at - release_margin`
is negative and a delayed request in that class can only leave the delay state through loss of signal,
a block, or the `delay_max` timeout.

Validated at load: `0 <= delay_at <= block_at <= 100`, `refresh` and `delay_max` positive,
`release_margin` in `[0,100]`, class names non-empty and unique, at least one class and one signal,
and `auth.mode` set.

## Identity classes

`match` uses the same grammar as [`policies`](access-control.md) (`groups`, `roles`, `scopes`,
`consumers`, `user_types`; any-of within a field, all fields must match). Prefer `groups`: they are
populated in both `oauth2` and `proxy` auth modes, whereas `user_types` exists only in `proxy` mode.

Classes are tried in order and the first match wins. A caller that matches **no** class is
critical and is never shed. A class with an empty `match` is rejected at load, since it would also
catch anonymous callers and defeat that guarantee.

## Behavior

For a request to a pool with a current saturation sample:

| Condition | Result |
|---|---|
| pool `waiting >= max_waiting` | block |
| `kv >= block_at` | block: `503` + `Retry-After` |
| `delay_at <= kv < block_at` | delay: wait up to `delay_max`, released once `kv < delay_at - release_margin` (or the signal disappears), otherwise `503` |
| `kv < delay_at` | proceed |

`Retry-After` is the refresh interval rounded up to whole seconds (minimum 1). A client that
disconnects while delayed is dropped. The check runs before the pool concurrency slot is taken, so
a shed request never holds capacity; response-cache hits are served before it.

Requests in the priority lane (header or [`server.priority_match`](./priority-routing#identity-based-priority-priority_match)) are **not** exempt: the shed check runs
before the reserved-slot acquire. Identity-based priority exemption is a later slice.

## Signal and degrade-off

Each replica scrapes `/metrics` of every pod in the pool every `refresh` and keeps, per pool, the
**maximum** across pods of:

- `vllm:kv_cache_usage_perc` (fraction, converted to %)
- `vllm:num_requests_waiting`, preferring the `{reason="capacity"}` series when present
- `vllm:num_preemptions_total` (rate, informational only)

Pods come from the same EndpointSlice discovery as `prefix_affinity` when it is active; otherwise
the member URL is scraped directly (one pod behind a Service, sampled per scrape). Member `headers`
are sent with the scrape.

Anything uncertain means **no signal, no shedding**: a non-vLLM backend, a missing
`vllm:kv_cache_usage_perc` gauge, a scrape error or timeout, unparseable output, or a sample older
than five refresh intervals all leave the pool unshed. Pods that fail are ignored; the pool still sheds
on the pods that answer.

## Metrics

- `gatewai_load_shed_total{pool,class,action}`: `delayed` counts every request that entered the
  delay branch; `blocked` counts rejections (immediate, or after `delay_max`).
- `gatewai_backend_saturation{pool,signal}`: latest `kv_cache` (%) and `waiting`.

## Scope

Enforcement applies to the **LLM proxy** (`provider` set, `POST /v1/*`, streaming and non-streaming)
on services that use a `backend_pool`. The direct-proxy path (multipart, KServe, inline backends
without a provider) is not covered: those backends expose no vLLM signal, so they degrade off
anyway. Extending shedding there is a follow-up. State is per replica, and enabling load shedding
on a running gateway needs a restart so the collector starts (class and threshold changes
hot-reload).
