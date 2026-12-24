# Nirn-proxy

> Maintained fork of [germanoeich/nirn-proxy](https://github.com/germanoeich/nirn-proxy), archived in March 2026. [FIXES.md](FIXES.md) lists what changed.

Nirn-proxy is a highly available, transparent & dynamic HTTP proxy that 
handles Discord ratelimits for you and exports meaningful prometheus metrics.

It is designed to be minimally invasive and exploits common library patterns to make the adoption as simple as a URL change.

#### Features

- Highly available, horizontally scalable
- Transparent ratelimit handling, per-route and global
- Works with any API version (Also supports using two or more versions for the same bot)
- Small resource footprint
- Works with webhooks
- Works with Bearer tokens
- Supports an unlimited number of clients (Bots and Bearer)
- Prometheus metrics exported out of the box
- Routes it does not know still work, therefore no need of updates for new routes introduced by Discord

### Usage
```sh
docker run -d --name nirn-proxy --restart unless-stopped \
  -p 127.0.0.1:8080:8080 -p 127.0.0.1:9000:9000 \
  ghcr.io/fcagreatgoals/nirn-proxy:1
curl -H "Authorization: Bot YOUR_TOKEN" http://localhost:8080/api/v10/users/@me
```

Requests come to port 8080, Prometheus metrics are at `:9000/metrics`. Pass the options below with `-e NAME=value`. The proxy has no authentication: publish its ports on a private address only.

Images are [here](https://github.com/FCAgreatgoals/nirn-proxy/pkgs/container/nirn-proxy), for amd64 and arm64, and binaries [here](https://github.com/FCAgreatgoals/nirn-proxy/releases).

The proxy sits between the client and discord. Instead of pointing to discord.com, you point to whatever IP and port the proxy is running on, so discord.com/api/v9/gateway becomes 10.0.0.1:8080/api/v9/gateway. This can be achieved in many ways, some suggestions are host remapping on the OS level, DNS overrides or changes to the library code. Please note that the proxy currently does not support SSL.

Configuration options are

| Variable        | Value                                       | Default |
|-----------------|---------------------------------------------|---------|
| LOG_LEVEL       | panic, fatal, error, warn, info, debug, trace | info    |
| PORT            | number                                      | 8080    |
| METRICS_PORT    | number                                      | 9000    |
| ENABLE_METRICS  | boolean                                     | true    |
| ENABLE_PPROF    | boolean                                     | false   |
| BUFFER_SIZE     | number                                      | 50      |
| OUTBOUND_IP     | string                                      | ""      |
| BIND_IP         | string                                      | 0.0.0.0 |
| REQUEST_TIMEOUT | number (milliseconds)                       | 5000    |
| CLUSTER_PORT    | number                                      | 7946    |
| CLUSTER_MEMBERS | string list (comma separated)               | ""      |
| CLUSTER_DNS     | string                                      | ""      |
| MAX_BEARER_COUNT| number                                      | 1024    |
| DISABLE_HTTP_2  | bool                                        | true    |
| BOT_RATELIMIT_OVERRIDES | string list (comma separated)       | ""      |
| DISABLE_GLOBAL_RATELIMIT_DETECTION | boolean                  | true    |
| MAX_RESERVE_HOLD | number (seconds)                           | 21600   |
| DISCORD_URL     | string                                      | https://discord.com |
| CLUSTER_ADVERTISE_ADDR | string                               | ""      |
| TELEMETRY_MODE  | boolean                                     | false   |
| TELEMETRY_LOG_SAMPLE | number, 0 to 1                         | 0       |
| TELEMETRY_SUMMARY_INTERVAL | number (seconds)                 | 300     |

Each variable is described in [CONFIG.md](CONFIG.md).

.env files are loaded if present

### Behaviour

The proxy listens on all routes and relays them to Discord, while keeping track of ratelimit buckets and making requests wait if there are no tokens to spare. The proxy fires requests sequentially for each bucket and ordering is preserved. Requests reach Discord as they came, except that the `X-RateLimit-Reserve` headers and those of the connection itself are removed, and `Accept-Encoding` is limited to gzip, which the proxy has to read. Any library compatible with Discord's API can be pointed at it, even with the library's own ratelimiting intact.

When using the proxy, it is safe to remove the ratelimiting logic from clients and fire requests instantly, however, the proxy does not handle retries. If for some reason (i.e shared ratelimits, internal discord ratelimits, etc) the proxy encounters a 429, it will return that to the client. It is safe to immediately retry requests that return 429, except those refused for their reserve, which say when to come back, or even setup retry logic elsewhere (like in a load balancer or service mesh).

The proxy also guards against known scenarios that might cause a cloudflare ban, like too many webhook 404s or too many 401s.

### Background work: `X-RateLimit-Reserve`

A request carrying `X-RateLimit-Reserve: N`, N from 1 to 100, leaves N percent of the capacity to the bot's other traffic: it goes out only while more than that share remains, both on the bot's global limit and on its route's bucket, and waits otherwise. A whole bucket always lets one through. Mark mass bans or role syncs with it, and the bot's own commands keep flowing during them. Requests without the header behave as before; the header can hold a request back, never move it ahead, and it never reaches Discord. A value outside 0 to 100 is refused with a 400.

Requests held on one bucket go lowest reserve first, the oldest first for equal ones: a request that leaves less to others is the more urgent. Requests without the header always go before held ones.

A held request keeps its connection open until it goes, or until its client gives up. `X-RateLimit-Reserve-Max-Wait: S` caps the hold at S seconds (decimals allowed), and `MAX_RESERVE_HOLD` caps every hold, on the bucket and on the global limit alike. As soon as a request is known to be held past that cap, the proxy answers at once with a 429 marked `generated-by-proxy`, whose `Retry-After` and `retry_after` say when to come back. A request held by the global limit is told to come back at least a second later. Neither header reaches Discord, and a malformed value is refused with a 400.

### Trying it beside the proxy you have

With `TELEMETRY_MODE=true` and `DISCORD_URL` set to the proxy you use today, nirn forwards every request as it comes and reports, as metrics and as a summary at `/nirn/telemetry`, what it would have done with each. [docs/TELEMETRY.md](docs/TELEMETRY.md) says how to read them.

### Proxy specific responses

The proxy may return a 408 Request Timeout if Discord takes more than $REQUEST_TIMEOUT milliseconds to respond. This allows you to identify and react to routes that have issues.

When the proxy cannot reach Discord, it answers 500. Its own 429s, for a request it will not hold any longer, carry the header `generated-by-proxy: true`.

### Limitations

The ratelimiting only works with `X-RateLimit-Precision` set to `seconds`. If you are using Discord API v8+, that is the only possible behaviour. For users on v6 or v7, please refer to your library docs for information on which precision it uses and how to change it to seconds.

Discord does not expose a bot's global limit. The proxy uses 50 requests per second, the documented one: set `BOT_RATELIMIT_OVERRIDES` for any bot whose limit Discord raised. The limit is counted per bot, over the whole cluster.

**Coming from another nirn-proxy:** upstream guessed that limit from the bot's size, 500 per second or more for a large bot. This one does not: such a bot gets 50 until you set `BOT_RATELIMIT_OVERRIDES=<user id>:<limit>`.

### Checking the proxy against Discord

[bucketmap](https://github.com/FCAgreatgoals/bucketmap) walks a test guild through every Discord REST route a bot can reach, a few requests each, and reports what each answered and which bucket it fell in. Run it once against Discord and once through the proxy, then compare: the proxy conforms when every step answers the same and nothing through it hits a 429.

```sh
go install github.com/FCAgreatgoals/bucketmap/cmd/bucketmap@latest
bucketmap run -guild GUILD_ID -users USER1,USER2,USER3,USER4 -report direct.json
bucketmap run -api http://localhost:8080/api/v10 -guild GUILD_ID -users USER1,USER2,USER3,USER4 -report proxied.json
bucketmap compare direct.json proxied.json
```

### High availability

The proxy can be run in a cluster by setting either `CLUSTER_MEMBERS` or `CLUSTER_DNS` env vars. When in cluster mode, all nodes are a suitable gateway for all requests and the proxy will route requests consistently using the bucket hash.

It's recommended that all nodes are reachable through LAN. Please reach out if a WAN cluster is desired for your use case.

If a node cannot be connected to, the others set it aside for ten seconds, longer if it keeps failing, and send its requests to the next node. A request already on its way to a node that fails gets a 429 with a one second wait and the header `generated-by-proxy: true`, so that clients retry it.

The cluster uses [SWIM](https://www.cs.cornell.edu/projects/Quicksilver/public_pdfs/SWIM.pdf), which is an [AP protocol](https://en.wikipedia.org/wiki/CAP_theorem) and is powered by hashicorps excellent [memberlist](https://github.com/hashicorp/memberlist) implementation.

Being an AP system means that the cluster will tolerate a network partition and needs no quorum to function. In case a network partition occurs, you'll have two clusters running independently, which may or may not be desirable. Configure your network accordingly.

In case you want to specifically target a node (i.e, for troubleshooting), set the `nirn-routed-to` header on the request. The value doesn't matter. This will prevent the node from routing the request to another node.

During recovery periods or when nodes join/leave the cluster, you might notice increased 429s. This is expected since the hashing table is changing as members change. Once the cluster settles into a stable state, it'll go back to normal.

Global ratelimits are handled by a single node on the cluster, however this affinity is soft. There is no concept of leader or elections and if this node leaves, the cluster will simply pick a new one. This is a bottleneck and might increase tail latency, but the other options were either too complex, required an external storage, or would require quorum for the proxy to function. Webhooks and other requests with no token bypass this mechanism completely.

The best deployment strategy for the cluster is to kill nodes one at a time, preferably with the replacement node already up. While nodes of an older version remain, a request held by `X-RateLimit-Reserve` may ignore its max wait: an older owner of the global limit does not know how to answer without waiting.

### Bearer Tokens

Bearer tokens are first class citizens. They are treated differently than bot tokens, while bot queues are long lived and never get evicted, Bearer queues are put into an LRU and are spread out by their token hash instead of by the path hash. This provides a more even spread of bearer queues across nodes in the cluster. In addition, Bearer globals are always handled locally. You can control how many bearer queues to keep at any time with the MAX_BEARER_COUNT env var.

### Why?

As projects grow, it's desirable to break them into multiple pieces, each responsible for its own domain. Discord provides gateway sharding on their end but REST can get tricky once you start moving logic out of the shards themselves and lose the guild affinity that shards inherently have, thus a centralized place for handling ratelimits is a must to prevent cloudflare bans and prevent avoidable 429s. At the time this project was created, there was no alternative that fully satisfied our requirements like multi-bot support. We are also early adopters of Discord features, so we need a proxy that supports new routes without us having to manually update it. Thus, this project was born.

### Resource usage

This depends on your traffic and on how many routes and channels you use. The proxy runs comfortably on a cheap VPS or an ARM based system.

### Metrics / Health

| Key                                | Labels                                 | Description                                                |
|------------------------------------|----------------------------------------|------------------------------------------------------------|
|nirn_proxy_error                    | none                                   | Counter for errors                                         |
|nirn_proxy_requests                 | method, status, route, clientId        | Histogram that keeps track of all request metrics          |
|nirn_proxy_open_connections         | route, method                          | Gauge for open client connections with the proxy           |
|nirn_proxy_requests_routed_sent     | none                                   | Counter for requests routed to other nodes                 |
|nirn_proxy_requests_routed_received | none                                   | Counter for requests received from other nodes             |
|nirn_proxy_requests_routed_error    | none                                   | Counter for requests routed that failed                    |
|nirn_proxy_reserve_held             | lane                                   | Counter for requests held by their `X-RateLimit-Reserve`, on the global limit (`global`) or on their bucket (`bucket`) |
|nirn_proxy_reserve_refused          | none                                   | Counter for requests answered with a 429 because their reserve would hold them past their max wait |
|nirn_proxy_invalid_requests         | status                                 | Counter for responses Discord counts as invalid (401, 403, and 429 not scoped shared) |
|nirn_proxy_invalid_requests_window  | none                                   | Gauge for invalid requests over the last ten minutes, against Discord's limit of 10,000 per IP |

Note: 429s can produce two status: 429 Too Many Requests or 429 Shared. The latter is only produced for requests that return with the x-ratelimit-scope header set to "shared", which means they don't count towards the cloudflare firewall limit and thus should not be used for alerts, etc.

The proxy has an internal endpoint located at `/nirn/healthz` for liveliness and readiness probes.

On shutdown, requests that would wait get a 429 marked `generated-by-proxy` at once, and those already sent have twenty seconds to finish.

The port has no authentication: whoever reaches it sends requests to Discord from its IP, and in a cluster can spend a bot's global limit through `/nirn/global`. Keep it on a private network, and `CLUSTER_PORT` with it: a node that joins the cluster is sent requests, tokens included.

### Profiling

The proxy can be profiled at runtime by enabling the ENABLE_PPROF flag and browsing to `http://ip:7654/debug/pprof/`

### Related projects

[nirn-probe](https://github.com/germanoeich/nirn-probe) - Checks and alerts if a server is cloudflare banned

[bucketmap](https://github.com/FCAgreatgoals/bucketmap) - Index of every Discord REST route and its rate limit, with a conformance engine to check the proxy against Discord

##### Acknowledgements
- [Eris](https://github.com/abalabahaha/eris) - used as reference throughout this project
- [Twilight](https://github.com/twilight-rs) - used as inspiration and reference
- [@bsian](https://github.com/bsian03) & [@bean](https://github.com/beanjo55) - for listening to my rants and providing assistance
