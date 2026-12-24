# Telemetry mode

Before handing its traffic to nirn-proxy, a bot can put it in front of the
proxy it already uses and read what nirn would have done with each request:

```
bot -> nirn-proxy (telemetry) -> current proxy -> Discord
```

The current proxy is any proxy that takes Discord's API: another nirn-proxy, of
any version or fork, or one built on `@discordjs/rest`. It keeps deciding. nirn forwards each request at once, works
out beside it whether it would have sent, held or refused it, and compares
that with what happened.

## Turning it on

| Variable | Value | Default |
|---|---|---|
| `TELEMETRY_MODE` | `true` to turn it on | `false` |
| `DISCORD_URL` | the current proxy, scheme and host only. Set it: left out, requests go straight to Discord and nothing holds them | `https://discord.com` |
| `TELEMETRY_LOG_SAMPLE` | share of the disagreements to log, 0 to 1 | `0` |
| `TELEMETRY_SUMMARY_INTERVAL` | seconds between two summaries in the log, 0 for none | `300` |

`BOT_RATELIMIT_OVERRIDES` applies as usual. The detection of the global limit does not: give raised limits there. The cluster variables do not: each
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

With `X-Proxy-Sent`, a comparison is counted as `full`. Without it, nirn reads in
the answer who made it, and the comparison is `inferred`:

| The answer has | So it comes from |
|---|---|
| `Generated-By-Proxy: true` | the proxy |
| `Cf-Ray`, or Discord's rate limit headers | Discord: all of its answers have a `Cf-Ray` |
| neither, when others had a `Cf-Ray` | the proxy, which passes that header on |
| neither, and no other had one | unknown: the comparison is `degraded` |

A 401, a 404 or a 429 of the proxy's own is a request it did not send. Any other
error of its own (a timeout, a 500) is counted apart, for Discord may have had
the request. The proxy must be reached directly: behind Cloudflare, its own
answers would have a `Cf-Ray` too.

A proxy that drops Discord's rate limit headers leaves nirn blind to the
buckets.

### In front of another nirn-proxy

```
bot -> nirn-proxy (telemetry) -> other nirn-proxy, unmodified -> Discord
```

```
docker network create nirn
docker run -d --name current --network nirn <image of the other nirn-proxy>
docker run -d --name telemetry --network nirn -p 127.0.0.1:8080:8080 \
  -e TELEMETRY_MODE=true -e DISCORD_URL=http://current:8080 ghcr.io/fcagreatgoals/nirn-proxy:1
```

Tried in front of germanoeich/nirn-proxy (97b3251), DraftBot/nirn-proxy
(6d8f2bd) and its `feat/sliding-window-ratelimiter` branch (f5aa9eb), against a
simulator of Discord. They pass on Discord's headers and mark the 429s they
make, so every comparison is at least `inferred`.

What stays unknown is **how long the other nirn held a request**. It says so
nowhere, and the time it took to answer is that wait and Discord's latency
together. That time is reported for what it is, the most the wait can have been:
`at_most` in the metrics, `wait the upstream hides` in the summary. A hold of
nirn's only counts as one for nothing beyond it, so that figure is a minimum.

Also unknown: why it refused a request with a 429 of its own and, in a cluster,
whether another of its nodes had sent it first.

### In front of `@discordjs/rest`

```
bot -> nirn-proxy (telemetry) -> reference/ -> Discord
```

[`reference/`](../reference) is a proxy around `@discordjs/rest` that sends the
three headers: every comparison is `full`, waits included. Same commands, with
its image in place of the other nirn-proxy's.

## Metrics

Routes are templates (`/channels/{channel_id}/messages`), never ids or tokens.

| Metric | Labels | What it counts |
|---|---|---|
| `nirn_telemetry_requests` | `route`, `method`, `detail` | requests compared, `full`, `inferred` or `degraded` |
| `nirn_telemetry_decisions` | `route`, `method`, `action`, `reason` | what nirn would have done: `send`, `hold`, `refuse` |
| `nirn_telemetry_discord_429` | `route`, `method`, `scope`, `nirn` | 429s from Discord, `avoided` by nirn or `missed` |
| `nirn_telemetry_unattributed_429` | `route`, `method`, `nirn` | 429s that may be Discord's or the proxy's, by what nirn would have done |
| `nirn_telemetry_upstream_refused` | `route`, `method`, `reason`, `nirn` | requests the proxy refused by itself, by what nirn would have done |
| `nirn_telemetry_unneeded_hold_seconds` | `reason`, `detail` | how much longer nirn would have held a request Discord accepted, at least when `detail` is not `full` |
| `nirn_telemetry_wait_seconds` | `side` | holds: `predicted`, `actual`, or `at_most` when the proxy does not tell |
| `nirn_telemetry_added_latency_seconds` | | time nirn itself adds to a request, the network hop excluded |
| `nirn_telemetry_upstream_errors` | | requests the current proxy did not answer, or answered with an error of its own |
| `nirn_telemetry_predictor_errors` | `kind` | `panic` and `dropped` events |

## How it decides

The prediction follows the rules of the queues: one request at a time per
bucket, a bucket shut once emptied until its reset and a margin, a sliding
global window per bot, sublimits, refusals waited out, and
`X-RateLimit-Reserve`. The buckets are read from the answers that come back.

A request the proxy refused is decided a tenth of a second later, once the
answer that made it refuse has had time to come. A request nirn
would still be holding when its answer arrives stays open: the
answers to the requests before it, which nirn would have waited for, may push
it further. Its own 429, which nirn would not have seen, never counts as
something nirn knew.

A 429 is `avoided` when nirn would have sent the request after the refusal had
lifted, and `missed` otherwise. When Discord refused one request of a bucket and
took a later one, nirn would have sent the first and held the second: as many
went, so neither counts against it. Likewise, of requests that came together,
the current proxy may take others first: nirn's places go to those.

## What it costs

Turned off, nothing: the mode is chosen once, when nirn starts, and no code of
the proxy names anything of it. No goroutine, no queue, no metric is made. Tests
hold it to that, and hold what a request allocates to a ceiling
(`lib/telemetry_off_test.go`).

Turned on, a request takes about 0.01 ms in nirn itself, and one more network
hop. `nirn_telemetry_added_latency_seconds` measures the former as it runs, and
`go test ./lib -run '^$' -bench . -benchmem` both modes.

## What the numbers are not

**They are an estimate.** Had nirn held a request, what followed would have
changed: the bot would have waited, not retried, and the next answers would
have been others. Two more limits:

- Discord's latency is an average of the recent answers.
- A request the proxy refused never reached Discord: whether Discord would have
  taken it is unknown.

Compare trends over hours, not single requests.
