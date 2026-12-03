# JSON-RPC alerting

This page is the runbook for the alerts in
[`observability/alerts/ucl-jsonrpc.rules.yml`](https://github.com/koru-labs/ucl/blob/main/observability/alerts/ucl-jsonrpc.rules.yml).
Every alert below has a section with the same name as its `alertname`, which is
what its `runbook_url` annotation links to.

## Prerequisites

A node exports nothing unless it is started with `--prometheus <addr:port>`,
which is empty by default. That listener serves the whole default Prometheus
registry: the JSON-RPC series below, the Go runtime series, and everything else
the process registers.

The rules assume:

- **A scrape interval of 15s or finer.** Every `rate()` and
  `histogram_quantile()` uses a 5m window, which needs at least four samples
  before it says anything useful.
- **One job for the RPC-serving nodes.** `job="ucl"` appears in the
  `ucl-jsonrpc.availability` group and nowhere else; change it to match your
  scrape config. The `edge_json_rpc_*` names are unique to ucl, so no other
  rule needs a job matcher.
- **`ucl-jsonrpc.config` matches your flags.** Five limits are recorded as
  label-less series at the top of the rule file, and the utilization rules join
  against them. If you run with non-default limits, edit them there rather than
  in each alert.

| Config series | Flag | Default |
| --- | --- | --- |
| `ucl:jsonrpc_ws_max_connections:config` | `--json-rpc-ws-max-connections` | 1024 |
| `ucl:jsonrpc_filter_limit:config` | `--json-rpc-filter-limit` | 10000 |
| `ucl:jsonrpc_ws_max_in_flight:config` | `--json-rpc-ws-max-in-flight` | 256 |
| `ucl:jsonrpc_debug_concurrency_limit:config` | `--concurrent-requests-debug` | 32 |
| `ucl:jsonrpc_in_flight_high:config` | alert threshold only | 256 |

Validate the rules and their unit tests after any edit:

```bash
make check-alerts
```

## The metrics these rules read

All of them come from [`jsonrpc/metrics.go`](https://github.com/koru-labs/ucl/blob/main/jsonrpc/metrics.go).

| Series | Type | Labels |
| --- | --- | --- |
| `edge_json_rpc_request_total` | counter | `method`, `transport` |
| `edge_json_rpc_request_errors` | counter | `method`, `code`, `transport` |
| `edge_json_rpc_request_in_flight` | gauge | `method` |
| `edge_json_rpc_rejected` | counter | `reason` |
| `edge_json_rpc_request_duration_seconds` | histogram | `method` |
| `edge_json_rpc_request_response_size_bytes` | histogram | `method` |
| `edge_json_rpc_filters_live` | gauge | — |
| `edge_json_rpc_ws_connections` | gauge | — |
| `edge_json_rpc_unhealthy` | gauge | — |
| `edge_json_rpc_ws_subscriptions_dropped` | counter | `cause` |
| `edge_json_rpc_ws_evictions` | counter | — |
| `edge_json_rpc_ws_upgrade_failed` | counter | — |
| `edge_json_rpc_debug_in_flight` | gauge | — |
| `edge_json_rpc_cache_block_lookups` | counter | `result` |
| `edge_json_rpc_cors_origin_denied` | counter | — |

Two properties of these series shape the rules:

- **Per-method series are created on a method's first call.** A node that has
  served no RPC traffic since boot looks identical to one with `--prometheus`
  unset, which is what `UCLRPCMetricsMissing` covers. It also means a ratio
  whose numerator has never been non-zero evaluates to nothing rather than to
  zero, so "no alert" and "no data" are the same thing for a method that has
  never failed. That is the safe direction for threshold alerts.
- **The method label is drawn from a frozen set.** A call to an unregistered
  method is counted as a `method_not_found` rejection and gets no labelled
  series, so a caller cannot create time series by sending junk.

### The transport label is only on the counters

`transport` is `http` or `ws`, and it is carried by
`edge_json_rpc_request_total` and `edge_json_rpc_request_errors` only. The two
histograms and the in-flight gauge are deliberately whole:

- One histogram child is a **series per bucket** plus `_sum` and `_count` —
  fourteen for latency, nine for response size, against one for a counter — so
  splitting them by transport doubles the per-method cost that lazy child
  creation exists to keep down. The question the label is there
  to answer, whether websockets are failing or have gone quiet while HTTP is
  fine, is a matter of call and error rates.
- In-flight depth is read to decide whether the node is overloaded, and the
  answer does not depend on how the work arrived.

So there is **no per-transport p99**. If you need to know whether websocket
calls are slower than HTTP ones, the answer is not in these series.

Every rule that predates the label aggregates it away (`sum by (job, instance,
method)`), so the per-method alerts behave exactly as before.

### Halt state is a gauge

`edge_json_rpc_unhealthy` is what `GET /health` answers: **1** once the node has
halted for the migration to pitau, **0** while it serves. Unhealthy is the 1 so
the alert is a plain `== 1`; with the polarity reversed, a node that had
published nothing would be indistinguishable from a halted one.

It is published before the listener comes up and refreshed every 10 seconds, so
it does not depend on anything probing `/health` — which matters, because a halt
is exactly when the load balancer drains the node and stops asking it anything.
The health handler publishes it too, so the gauge also matches the last answer a
prober was actually given.

### Error codes are not interchangeable

`edge_json_rpc_request_errors` carries the JSON-RPC error code, and only some
codes mean the node is unhealthy:

| Code | Meaning | Fault |
| --- | --- | --- |
| `-32603` | internal error | **this node** |
| `-32000` | timeout: EVM execution or batch deadline | **this node** |
| `-32005` | limit exceeded: response cap, websocket in-flight | this node refusing work |
| `-32600` | invalid request | the caller, mostly |
| `-32601` | unknown method or subscription | the caller |
| `-32602` | invalid params | the caller |

`-32600` is the catch-all: the dispatcher wraps any plain `error` an endpoint
returns as an invalid-request error, so contract reverts, `nonce too low`, and
`insufficient funds` all land there. On a busy chain it is routinely the largest
error class, which is why there is no alert on a blanket error ratio — it would
page on normal client behaviour. Alert on `-32603` and `-32000` instead.

### Ratios are guarded by traffic

Every error-ratio alert carries `and ucl:jsonrpc_requests:rate5m > 0.1`: about
six calls a minute. Without it, one failed call to an idle method is a 100%
error ratio.

## Availability

### UCLRPCTargetDown

Prometheus has not scraped the node for 5 minutes. Nothing else here can fire
for that node while this is active, so treat it first.

Check the process is alive, then that the `--prometheus` listener is reachable
from Prometheus: `curl -s <node>:<prometheus-port>/metrics | head`. A node that
serves RPC fine but is unscraped is still an alerting outage.

### UCLRPCMetricsMissing

The node is scraped but exports no `edge_json_rpc_request_total` at all after 30
minutes. Either it is not serving RPC, or it has served no call since boot.

Scope this alert to the RPC-serving job only. On a validator that intentionally
exposes no RPC it is a permanent false positive — drop it from that job's rules
rather than raising the `for`.

### UCLRPCNoTraffic

No node in the fleet has served a call for 15 minutes while at least one is up.
Work outwards: load balancer health checks, DNS, the listener itself.

**This fires on purpose during a migration cutover.** Once a node halts for the
migration to pitau, `GET /health` answers 503, the load balancer drains it, and
traffic goes to pitau's nodes. Silence this alert for the cutover window.

## Errors

### UCLRPCInternalErrorRateHigh

More than 1% of one method's calls on one node returned `-32603` for 10
minutes. An internal error is a fault on the node, not bad input: a marshalling
failure, or an endpoint returning something the dispatcher cannot encode.

Check that node's logs for the method — `logInternalError` records every one with
its cause. If it is confined to one node, drain it; if it is fleet-wide, suspect
the last deploy or a state problem behind the method.

### UCLRPCInternalErrorRateCritical

The same signal at 5% for 5 minutes. One method is substantially broken on that
node. Drain it and keep the logs.

### UCLRPCTimeoutErrorRateHigh

More than 2% of a method's calls ended in `-32000` for 10 minutes: EVM
execution hit its deadline, or a batch ran past the request timeout mid-flight.

Usually `eth_call` or `eth_estimateGas` against expensive contract code, and
often one caller. Compare with `UCLRPCLatencyP99High` for the same method: if
p99 moved with it, the node is slow; if only timeouts moved, the calls got more
expensive. `--rpc-gas-cap` is the lever for the latter.

### UCLRPCLimitExceededErrorsHigh

More than 2% of a method's calls returned `-32005` for 10 minutes: responses
over the 25 MiB cap (`--json-rpc-max-response-size`), or the websocket
in-flight limit. Check `UCLRPCLargeResponses` and the `response_too_large`
rejection reason to tell the two apart.

## Latency

### UCLRPCLatencyP99High

A method's fleet p99 has been over 2.5s for 10 minutes. The quantile is taken
from buckets summed across nodes, so this is a real fleet p99 and not an average
of per-node quantiles.

2.5s is a bucket boundary, chosen so the quantile does not have to interpolate
to decide the threshold. The request timeout is 30s; at this point clients with
shorter deadlines are already giving up.

### UCLRPCDebugLatencyP99High

The same for `debug_*` methods, at 10s. Tracing is expected to be slow. What
this catches is debug calls holding handlers long enough to starve ordinary
traffic — check `--concurrent-requests-debug` (32 by default) and the
`debug_concurrency_limit` rejection rate alongside it.

### UCLRPCRequestsNearTimeout

More than 1% of a method's calls took over 10 seconds. Steadier than a p99 up
at the top of the bucket range, where interpolation across the 10s-to-30s gap
says little. Treat it as the early warning for timeouts: the 30s cap is next.

### UCLRPCLargeResponses

More than 1% of a method's responses exceeded 2 MiB for 15 minutes. Not a fault
on its own, but marshalling is where a large response burns its time, and at 25
MiB the call fails as `response_too_large`. Usually unbounded `eth_getLogs`
ranges; the block-range and log-query limits are the levers.

## Saturation

### UCLRPCCapacityRejections

A node has been turning calls away at more than 0.05/s for 10 minutes because a
configured limit, not the hardware, is the binding constraint. The `reason`
label says which:

| Reason | Flag |
| --- | --- |
| `ws_connection_limit` | `--json-rpc-ws-max-connections` |
| `ws_in_flight_limit` | `--json-rpc-ws-max-in-flight` |
| `ws_in_flight_limit_per_conn` | `--json-rpc-ws-max-in-flight-per-connection` |
| `filter_limit` | `--json-rpc-filter-limit` |
| `filter_limit_per_conn` | `--json-rpc-filter-limit-per-connection` |
| `debug_concurrency_limit` | `--concurrent-requests-debug` |

Decide whether the limit is too low for honest load or the load is abusive.
Per-connection reasons point at one client; node-wide reasons point at demand.

### UCLRPCCapacityRejectionsCritical

The same at 1/s for 5 minutes. The node is shedding load. Raise the limit or
shed upstream.

### UCLRPCDegradedRejections

Work was accepted and then abandoned, at over 0.1/s for 10 minutes:

- `batch_deadline_exceeded` — a batch ran out of time and everything still
  queued behind it was dropped. The node is too slow for the batch sizes it is
  being sent, or the batches are too large (`--json-rpc-batch-request-limit`,
  `--json-rpc-batch-cost-limit`).
- `response_too_large` — the serialized response passed the 25 MiB cap.

Unlike the capacity class, these cost real work before the rejection, so they
hurt throughput as well as the caller.

### UCLRPCClientRejectionSpike

Malformed, oversized, or unknown-method requests at over 20/s for 10 minutes.
Nothing is wrong with the node; it is spending CPU parsing and refusing. Either
abuse or one broken client. `malformed_request` and `method_not_found` point to
a client bug or a scanner; `body_too_large` and `ws_frame_too_large` to a client
that does not know the limits (`--max-request-body-size`,
`--websocket-read-limit`, 8 KiB by default).

Informational by design. Promote it to a warning if your endpoint is not public.

### UCLRPCWSConnectionsNearLimit

Open websocket connections have been above 80% of the configured maximum for 10
minutes. At the cap, new connections are refused with a 503 before the upgrade,
which clients see as a connection failure rather than an RPC error.

### UCLRPCWSConnectionsAtLimit

Above 95%. The node is about to refuse upgrades. Shift clients or raise the
limit now.

### UCLRPCFiltersNearLimit

Live filters and subscriptions have been above 80% of the node-wide limit for 10
minutes. At the cap, `eth_subscribe` and `eth_newFilter` start failing. Every
log filter is matched against every log of every block, so a high filter count
also costs block-processing time.

### UCLRPCFilterLeak

The live filter count has risen without falling for 2 hours and is past half the
limit. Filters are released when a client unsubscribes or its socket drops, so
monotonic growth is a leak rather than demand: either subscriptions are not
being released on disconnect, or one client installs filters in a loop.

Compare with `edge_json_rpc_ws_connections`. Filters climbing while connections
are flat means filters are not being released for live connections.

### UCLRPCInFlightHigh

In-flight depth on one node stayed above `ucl:jsonrpc_in_flight_high:config`
for 10 minutes. The HTTP side has **no** concurrency cap, so depth is the only
warning before the node runs out of memory or sockets. Break it down by `method`
to see what is piling up, and compare with the latency alerts: depth without
latency means more traffic, depth with latency means the node cannot keep up.

### UCLRPCInFlightStuck

The node reports in-flight requests but has served nothing for 15 minutes — far
past both the 30s request timeout and the 5s debug tracer timeout. Either a
handler is wedged, or the gauge is: the depth is decremented by a deferred
recorder, so a handler that never returns leaves the gauge high forever.

Check the method label, then the node's goroutine profile. If the node is
serving traffic normally and only the gauge is stuck, it clears on restart —
note it, because the gauge is also what `UCLRPCInFlightHigh` reads.

## Halt and health

### UCLRPCNodeUnhealthy

One node reports itself unhealthy while others in the job are still serving, so
the load balancer has drained this one alone. It has either halted for the
migration ahead of the fleet, or cannot evaluate its halt rule at all —
`MigrationHealth` returns an error for a node with no head block, and for one
whose halt rule cannot be read.

Check the node's logs for `migration cutover` and for the halt rule, then
compare its head with the rest of the fleet. A node halting early is a
configuration difference, not a fault in the node.

The alert is scoped to nodes that are anomalous relative to their job, so a
whole-fleet halt is reported by `UCLRPCFleetHalted` instead and not by this.

### UCLRPCFleetHalted

Every node in the job reports itself unhealthy: the cutover has happened, the
whole fleet is drained, and traffic belongs to pitau now.

Informational on purpose — this is the expected end state. What to check is that
**pitau** is answering, not that ucl is. Expect `UCLRPCNoTraffic` alongside it;
silence both for the cutover window.

## Websockets

### UCLRPCWSPeersEvicted

Peers are being dropped because they stopped draining their sockets. Each
connection has a 256-frame outbound queue; when it fills, the peer is evicted
with its subscriptions rather than buffered for indefinitely.

One eviction is a slow client. A sustained rate is either a client that cannot
keep up with a log subscription — the queue has to absorb one frame per matching
log of every block — or the node producing updates faster than any client can
read them. Check `edge_json_rpc_filters_live` and the subscriptions dropped
under `cause="queue_overflow"`: a single client with a wide log filter accounts
for most of these.

This is counted apart from the subscriptions it takes with it, because a peer
evicted mid-request holds no subscription at all and shows up only here.

### UCLRPCWSSubscriptionChurnHigh

Clients are disconnecting and taking their subscriptions with them at a high
rate (`cause="peer_gone"`). Every client that ever disconnects passes through
here, so a low rate is ordinary.

Compare with `edge_json_rpc_ws_connections`. Churn with a flat connection count
means clients are reconnecting in a loop, which costs a filter install and a
timeout-heap insertion every time; churn with a falling connection count means
clients are going away and staying away.

Informational by design. Promote it if your clients are long-lived by contract.

### UCLRPCWSUpgradeFailures

Requests to `/ws` are not completing the websocket handshake. The client sees a
failed connection and no JSON-RPC error at all, which is why nothing else here
catches it.

A proxy that strips `Connection` and `Upgrade` headers is the usual cause — the
node answers 400 and the client never learns why. A client speaking plain HTTP
to the websocket path does the same thing.

Note that the connection slot is taken before the upgrade is attempted and
released after, so a node failing every upgrade looks like idle websocket
capacity rather than like a node nobody can reach.

### UCLRPCWebsocketTrafficStopped

No websocket call has been served fleet-wide for 15 minutes while HTTP is still
carrying real traffic. This is the question the `transport` label exists to
answer: the websocket path is broken, rather than the fleet being idle.

Work outwards from the proxy. An upgrade the load balancer refuses never reaches
a node, so there is nothing in the node's own metrics except this silence —
check `UCLRPCWSUpgradeFailures` to tell "the upgrade reached us and failed" from
"the upgrade never arrived".

This cannot fire on a node that has never served a websocket call, because the
`transport="ws"` series would not exist. That is the safe direction, and it is
the same property `UCLRPCMetricsMissing` covers for RPC as a whole.

### UCLRPCWebsocketFaultRateHigh

More than 2% of calls arriving over websockets ended in `-32603` or `-32000`.
The same two fault classes as the per-method error alerts, aggregated by
transport instead of by method.

Run the same ratio for `transport="http"`. If HTTP is clean, the fault is in the
websocket path — most likely the in-flight limits, which answer `-32005`, or a
handler that behaves differently when it cannot write back to its peer. If both
transports are equally bad, use the per-method alerts instead: this one only
tells you the fault is not transport-specific.

## Internals

### UCLRPCDebugThrottleNearLimit

Debug tracing has been running at over 80% of `--concurrent-requests-debug` (32
by default) for 10 minutes. At the cap, further debug calls wait for a permit
until `--json-rpc-debug-trace-timeout` and then fail as
`debug_concurrency_limit`.

This is the warning that used to be missing entirely: before the gauge existed,
the first sign the throttle was full was it refusing work. Check which
`debug_*` methods are in flight and whether one caller is tracing in a loop.
Compare with `UCLRPCDebugLatencyP99High`: slow traces hold permits longer, so
latency and depth usually move together.

### UCLRPCCacheHitRateLow

Fewer than half the cacheable block lookups are being served from the block
cache. Every miss reloads the block and its receipts from storage, which is
latency on `eth_getTransactionReceipt` that no other alert attributes to the
cache.

The ratio counts only `result="hit"` and `result="miss"`. Blocks with fewer than
ten transactions are never stored, so they are counted as `uncacheable` and left
out — including them would make this a measure of how full the chain's blocks
are rather than of whether the cache is working. The remaining outcomes are
`absent` (no block at that height, which is normal when a query races the head)
and `error`, which has its own alert below.

The levers are `--block-cache-ttl` and `--block-cache-capacity`. A hit rate that
falls after a traffic change usually means the queried range outgrew the
capacity; one that was never high means the TTL is shorter than the interval
between repeat queries.

### UCLRPCCacheReceiptErrors

Block-cache lookups are failing because the receipts for a block could not be
loaded, or do not match its transactions. **This is not a cache problem** — the
cache is simply the first thing to notice it.

Storage for that node is inconsistent, and every receipt and log query touching
the affected blocks fails. Drain the node and check its storage; a resync is the
usual remedy. Critical because it is silent data loss from the caller's point of
view: the call returns an error rather than wrong data, but no other alert
attributes it to storage.

### UCLRPCCORSOriginDenied

Requests are arriving with an `Origin` header that is not in
`--access-control-allow-origins`. The node **serves these normally** — it just
omits the `Access-Control-Allow-Origin` header, and the browser discards the
response. The caller sees a CORS error that never reaches the node's logs, so
this counter is the only trace of it.

Zero unless that flag was narrowed from its `*` default. When it fires, either
the allowlist is missing an origin a legitimate client uses, or something is
calling the endpoint from a page that should not have it. The counter carries no
origin label, deliberately: the header is attacker-controlled, and labelling on
it would let any caller mint time series.

## What these alerts cannot see

Gaps worth knowing about on call, each needing a code change rather than a rule:

- **No outcome label on the latency histogram.** p99 blends successes with fast
  failures.
- **No per-transport latency.** The `transport` label is on the counters only,
  for the series-budget reason given above, so "websocket calls are slower than
  HTTP ones" is not a question these series can answer.
- **Websocket in-flight depth is not exported.** Only its rejections are, so
  `--json-rpc-ws-max-in-flight` has no utilization alert, unlike connections,
  filters, and the debug throttle. `ucl:jsonrpc_ws_max_in_flight:config` is
  recorded for dashboards and joins against nothing.
- **Content types are not validated at all,** so there is nothing to count. The
  JSON-RPC endpoint parses any `POST` body regardless of its `Content-Type`; a
  client sending `text/plain` is served, and one sending JSON as a form body
  fails as `malformed_request` like any other unparseable payload.
- **Subscriptions released on request are not counted.**
  `edge_json_rpc_ws_subscriptions_dropped` covers only the two abnormal causes,
  so a rise in it is always something going wrong — but it cannot be turned into
  "what share of subscriptions ended badly", because `eth_unsubscribe` and
  timeout reaping are not in the denominator. Use
  `edge_json_rpc_filters_live` for the population.
