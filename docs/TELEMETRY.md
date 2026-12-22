# Telemetry mode

Before handing its traffic to nirn-proxy, a bot can put it in front of the
proxy it already uses and read what nirn would have done with each request:

```
bot -> nirn-proxy (telemetry) -> current proxy -> Discord
```

The current proxy keeps deciding. nirn forwards each request at once, works
out beside it whether it would have sent, held or refused it, and compares
that with what happened.

## Turning it on

| Variable | Value | Default |
|---|---|---|
| `TELEMETRY_MODE` | `true` to turn it on | `false` |
| `DISCORD_URL` | the current proxy, scheme and host only | |
| `TELEMETRY_LOG_SAMPLE` | share of the disagreements to log, 0 to 1 | `0` |
| `TELEMETRY_SUMMARY_INTERVAL` | seconds between two summaries in the log, 0 for none | `300` |

`BOT_RATELIMIT_OVERRIDES` applies as usual. The cluster variables do not: each
instance predicts from the requests it sees, so run a single one. All of a
bot's requests must take the same path, or each proxy counts its limits on a
part of them only.

The summary is also at `/nirn/telemetry`, on the port requests come to.

## What it never does

- Hold, refuse, reorder or add a request. The bot is not identified with
  `/users/@me`: its id is read from the token.
- Change a request. Its headers, `Authorization` and `X-RateLimit-Reserve`
  included, and its body go through as they came. Only the hop-by-hop headers
  HTTP gives each connection are its own.
- Depend on the prediction. That runs on its own goroutine, fed by a bounded
  queue: when it lags, events are dropped and counted, and when it panics, it
  starts over.

One request is read before it leaves: a `PATCH` of a channel under 64 KB, whose
body says whether it is a rename. As with any Go HTTP client, a `GET` whose
idle connection the current proxy had just closed is sent again.

If the current proxy cannot be reached, the client gets a 502 with
`generated-by-proxy: true`.

## What the current proxy can say

These response headers are optional, and removed before the client sees them.
Any proxy can send them.

| Header | Value |
|---|---|
| `X-Proxy-Sent` | `true` if the request was sent to Discord, `false` if the proxy answered by itself |
| `X-Proxy-Wait-Ms` | milliseconds between receiving the request and sending it, or refusing it |
| `X-Proxy-Reason` | why it waited or was refused: `global`, `route`, `sublimit`, `shared`, `queue` (behind another request) or `other` |

Without `X-Proxy-Sent`, the comparison is degraded, and counted as such: a 429
is Discord's if it carries Discord's rate limit headers, and of unknown origin
otherwise, and how long the proxy waited is not known. A proxy that drops
Discord's rate limit headers also leaves nirn blind to the buckets.

[`reference/`](../reference) is a proxy around `@discordjs/rest` that sends
them.

## Metrics

Routes are templates (`/channels/{channel_id}/messages`), never ids or tokens.

| Metric | Labels | What it counts |
|---|---|---|
| `nirn_telemetry_requests` | `route`, `method`, `detail` | requests compared, `full` or `degraded` |
| `nirn_telemetry_decisions` | `route`, `method`, `action`, `reason` | what nirn would have done: `send`, `hold`, `refuse` |
| `nirn_telemetry_discord_429` | `route`, `method`, `scope`, `nirn` | 429s from Discord, `avoided` by nirn or `missed` |
| `nirn_telemetry_unattributed_429` | `route`, `method`, `nirn` | 429s that may be Discord's or the proxy's, by what nirn would have done |
| `nirn_telemetry_upstream_refused` | `route`, `method`, `reason`, `nirn` | requests the proxy refused by itself, by what nirn would have done |
| `nirn_telemetry_unneeded_hold_seconds` | `reason` | how much longer nirn would have held a request Discord accepted |
| `nirn_telemetry_wait_seconds` | `side` | holds, `predicted` and `actual` |
| `nirn_telemetry_added_latency_seconds` | | time nirn itself adds to a request, the network hop excluded |
| `nirn_telemetry_upstream_errors` | | requests the current proxy did not answer |
| `nirn_telemetry_predictor_errors` | `kind` | `panic` and `dropped` events |

## How it decides

The prediction follows the rules of the queues: one request at a time per
bucket, a bucket shut once emptied until its reset and a margin, a sliding
global window per bot, sublimits, refusals waited out, and
`X-RateLimit-Reserve`. The buckets are read from the answers that come back.

A request the proxy refused is decided a tenth of a second later, once the
answer that made it refuse has had time to come. A request nirn would still be holding when its answer arrives stays open: the
answers to the requests before it, which nirn would have waited for, may push
it further. Its own 429, which nirn would not have seen, never counts as
something nirn knew.

A 429 is `avoided` when nirn would have sent the request after the refusal had
lifted, and `missed` otherwise. When Discord refused one request of a bucket and
took a later one, nirn would have sent the first and held the second: as many
went, so neither counts against it.

## What the numbers are not

**They are an estimate.** Had nirn held a request, what followed would have
changed: the bot would have waited, not retried, and the next answers would
have been others. Two more limits:

- Discord's latency is an average of the recent answers.
- A request the proxy refused never reached Discord: whether Discord would have
  taken it is unknown.

Compare trends over hours, not single requests.
