# Reference proxy

A Discord proxy around [`@discordjs/rest`](https://www.npmjs.com/package/@discordjs/rest), to put behind nirn-proxy's [telemetry mode](../docs/TELEMETRY.md) and compare the two:

```
bot -> nirn-proxy (telemetry) -> this -> Discord
```

The library decides when a request may go, and refuses it with a 429 rather than hold it (`retries: 0`, `rejectOnRateLimit` always true). It never retries. What goes to Discord is what the client sent, its `Authorization`, version, headers and body included, and Discord's answer comes back as it was, errors included. Only the hop-by-hop headers and `X-RateLimit-Reserve*` are left out.

The library counts per instance: each `Authorization` has its own, which never leaves memory, and requests without one share another. Each answer says what happened to its request in the `X-Proxy-*` headers, which nirn takes out.

```sh
docker build -t nirn-reference reference
docker network create telemetry
docker run -d --network telemetry --name reference nirn-reference
docker run -d --network telemetry -p 127.0.0.1:8080:8080 -e TELEMETRY_MODE=true -e DISCORD_URL=http://reference:8080 ghcr.io/fcagreatgoals/nirn-proxy:1
curl localhost:8080/nirn/telemetry
```

| Variable | Value | Default |
|---|---|---|
| `DISCORD_URL` | where requests go, scheme and host | https://discord.com |
| `PORT`, `BIND_IP` | where it listens | 8080, 0.0.0.0 |
| `GLOBAL_LIMIT` | requests per second, per token | 50 |
| `REQUEST_TIMEOUT` | milliseconds Discord has to answer | 15000 |
| `MAX_TOKENS` | tokens kept at once, the least recently used go first | 1000 |
| `MAX_BODY_BYTES` | largest request body | 104857600 |

`/healthz` answers 200. `npm test` runs the tests.

What to know of the library when reading the comparison: it counts the global limit over a window it opens itself, it starts a new count for a bucket the first time it sees it, and, set to refuse, it does not remember a sublimit once it has refused for it.
