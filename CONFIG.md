# Config
All variables are optional unless stated otherwise

##### LOG_LEVEL
Logrus log level. Passed directly to [ParseLevel](https://github.com/sirupsen/logrus/blob/master/logrus.go#L25-L45)

Default: info

##### PORT
The port to listen for requests on

Default: 8080

##### METRICS_PORT 
The port to listen for metrics requests on

Default: 9000

##### ENABLE_METRICS
Toggle to enable and register metrics. Disabling may improve resource usage

Default: true

##### ENABLE_PPROF
Enables the performance profiling handler. Read more [here](https://github.com/google/pprof/blob/master/doc/README.md) The profiles are served on port 7654.

Default: false

##### BUFFER_SIZE
Size for the internal proxy go channels. Channels are used to synchronize and order requests. As each request comes in, it gets pushed to a channel. In go, channels can be buffered, this var defines the size of this buffer.
Decreasing this will improve memory usage, but beware that once a channel buffer is full, requests will fight to be added to the channel on the next free spot. This means that during high usage periods, a part of the requests will be unordered if this value is set too low. Bearer queues always use 5.

Default: 50

##### OUTBOUND_IP
The local address to use when firing requests to discord.

Example: `120.121.122.123`

##### BIND_IP
The IP to bind the HTTP server on (both for requests and metrics). 127.0.0.1 will only allow requests coming from the loopback interface. Useful for preventing the proxy from being accessed from outside of LAN, for example.

Example: `10.0.0.42` - Would only listen on LAN

Default: 0.0.0.0

##### DISCORD_URL
Where requests are sent, as a scheme and a host with no path. Useful to put the proxy in front of a Discord simulator or a recording proxy.

Default: https://discord.com

##### REQUEST_TIMEOUT
Defines the amount of time the proxy will wait for a response from discord. Does not include time waiting for ratelimits to clear.

Default: 5000 (milliseconds)

##### CLUSTER_PORT
Sets the port that's going to be used to communicate with other cluster members. Default 7946

##### CLUSTER_MEMBERS
Comma separated list of stable/known members of the cluster. Does not need to include all members, a gossip protocol is used for discovery. You may include a port along with the address and if you don't, CLUSTER_PORT is used. This variable overrides CLUSTER_DNS.

Example: `10.0.0.2,10.0.0.3:7244`

##### CLUSTER_ADVERTISE_ADDR
The address this node advertises to the other cluster nodes. Leave empty to let memberlist pick it. Inside a container that pick can be unreachable from the other nodes: set an IP address or a host name, or `auto` to take the IPv4 the machine's own host name resolves to, and the first non-loopback IPv4 when it resolves to none of the machine's.

On Docker Swarm, do not leave it empty: a task also has an address on `docker_gwbridge`, which no other node can reach, and memberlist can pick that one. Give each task a host name and advertise it (`auto` finds the same address):

```yaml
nirn-proxy:
    hostname: nirn_{{.Node.Hostname}}
    environment:
        - CLUSTER_ADVERTISE_ADDR=nirn_{{.Node.Hostname}}
```

Default: empty

##### CLUSTER_DNS
DNS address that will resolve to multiple members of the cluster. Does not need to include all members, a gossip protocol is used for discovery. While this is the recommended method of discovery for Kubernetes or similar, it does come with a limitation, which is that all nodes must use the same port for communication since DNS can't return port information. The port used by the proxy for requests is broadcasted automatically and doesn't need to be the same for nodes.

If using Kubernetes, create a headless service and use it here for easy clustering.

The name is looked up for 30 seconds at startup before giving up.

Example: `nirn-headless.default.svc.cluster.local` or `nirn.mydomain.com`

##### MAX_BEARER_COUNT
Bearer token queues max size. Internally, bearer queues are put in an LRU map, this env var represents the max amount of items for this map.
Requests are never interrupted midway, even when an entry is evicted. A low LRU size may cause increased 429s if a bearer token has too many requests queued and fires another one after eviction.
Default: 1024

##### MAX_RESERVE_HOLD
The longest, in seconds, a request carrying `X-RateLimit-Reserve` may be held back. One whose bucket is whole again only later is answered at once with a 429 saying when to retry, instead of keeping its connection open. A request can ask for less with `X-RateLimit-Reserve-Max-Wait`, never for more. The proxy's write timeout grows with it.

Default: 21600 (6 hours)

##### DISABLE_HTTP_2
Flag to disable HTTP/2 requests on the client that makes discord requests. Does not impact the http server.
This flag defaults to true due to go http2 support having a few minor issues that can cause requests to fail.

Default: true

##### BOT_RATELIMIT_OVERRIDES
Allows you to define custom global request limits for one or multiple bots. The default is 50, the limit Discord documents for every bot unless its support raises it. Set this for a bot whose limit was raised.

Format: Comma separated list of **user id** and limit combo, separated by `:`, the limit from 1 to 100000. Don't use application ids.
Example: `392827169497284619:100,227115752396685313:80`


##### DISABLE_GLOBAL_RATELIMIT_DETECTION
Disables the optimistic global rest limit detection, which infers the limit from /gateway/bot (50 for concurrency 1, 500 for concurrency 16, and a formula above). Discord does not document that relation, and /gateway/bot has a low ratelimit (2 requests per 5 seconds) that the bot's own shards need when they start.

Set it to false to bring the detection back. Otherwise use BOT_RATELIMIT_OVERRIDES for bots whose limit was raised.

Default: true

##### TELEMETRY_MODE
Forwards every request to `DISCORD_URL` as it comes, holding and refusing nothing, and reports what the proxy would have done with it. See [docs/TELEMETRY.md](docs/TELEMETRY.md).

Default: false

##### TELEMETRY_LOG_SAMPLE
In telemetry mode, the share, 0 to 1, of the disagreements with the proxy in place to write to the log.

Default: 0

##### TELEMETRY_SUMMARY_INTERVAL
In telemetry mode, how many seconds between two summaries in the log. 0 writes none.

Default: 300

## Unstable env vars
Collection of env vars that may be removed at any time, mainly used for Discord introducing new behaviour on their edge api versions

##### DISABLE_401_LOCK
The proxy answers a token's requests with a 401 for 30 seconds after Discord did, during normal operation or when asked who the bot is. This env disables this mechanism but not the logging for it.

Default: false

##### NODE_NAME
This node's name in the cluster, the host name by default. For debugging.
