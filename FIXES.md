# Fixes over upstream nirn-proxy

This branch starts from the last upstream commit (`germanoeich/nirn-proxy`,
`97b3251`, archived in March 2026) and fixes what the forks found wrong, one
bug at a time, each with a test that fails without the fix.

The forks were used as a catalogue of known bugs, not as code to merge. Every
entry below was checked against upstream itself: several fork fixes only
repair code the fork had changed, and are listed at the end as not applicable.

Evidence comes from three places: the upstream code, Discord's documentation,
and a capture of real Discord responses taken through a transparent proxy.

## Confirmed in upstream

| # | Bug | Evidence | Found in | Status |
|---|---|---|---|---|
| 1 | Does not build with Go 1.23+: the pinned `golang.org/x/net` uses a `go:linkname` newer toolchains reject | `link: invalid reference to syscall.recvmsg` | every stale fork | fixed: `x/net` v0.58, the newest that still builds with Go 1.25 |
| 2 | The global lock is dead code: `globalLockedUntil` is written after a global 429 and never read, so requests keep flowing into a global limit; it was also written with a compare-and-swap from zero that nothing reset | `grep globalLockedUntil` | davfsa | fixed, tested |
| 3 | Any 404 under `/webhooks/` locks the whole route as Unknown Webhook, including a deleted webhook *message* (10008), so later requests get a fake 404 until the queue is swept | code; Discord only asks to stop on an unknown webhook | bsian03, Melonly (test) | fixed, tested |
| 4 | The upstream URL is rebuilt from the decoded path: a keycap emoji `#️⃣` turns its `#` into a fragment and the reaction request reaches Discord truncated to `.../reactions/`. The hop between cluster nodes had the same bug, and read the request before checking it had been built | reproduced | bsian03 (partial fix) | fixed, tested end to end |
| 5 | Every `/channels/{id}` request, all methods, shares one queue across all channels: locking many channels during a raid serializes them, and one exhausted channel sleeps them all | code; `channel_id` is a major parameter | DraftBot, LorittaBot, TicketsBot | fixed, tested |
| 6 | `/guilds/{id}/channels` shares one queue across all guilds | code; `guild_id` is a major parameter | DraftBot, TicketsBot | fixed, tested |
| 7 | Within one interaction, the followup route (`POST /webhooks/{id}/{token}`) and the original response (`.../messages/@original`) run in separate queues, although Discord counts them together | capture: the four routes share one `X-RateLimit-Bucket` | davfsa, Melonly (through bucket learning) | fixed: one queue per interaction for its webhook routes, tested |
| 8 | Interaction endpoints wait on and spend the global limit, which Discord documents they are exempt from | docs, "Global Rate Limit" | Melonly | fixed, tested |
| 9 | A channel rename or topic change shares its queue with every other channel edit, and after its sublimit 429 only the bucket's short reset was slept, so each following rename went back into the sublimit | @discordjs/rest `hasSublimit` | none | fixed, tested |
| 10 | Invalid requests (401, 403, non-shared 429) are not tracked, although 10,000 in ten minutes gets the IP banned | docs, "Invalid Request Limit" | Melonly | fixed: metrics and warnings (Melonly also stops sending at 9,500) |
| 11 | `strings.SplitN(url, "?", 1)` never splits, so `isInteraction` inspects the query string too and a long query value exempts a request from the 401 lock | Go semantics | Melonly | fixed, tested |
| 12 | The global limit is inferred from `max_concurrency` (500, or 25 per unit), a heuristic Discord does not document, at the cost of a `/gateway/bot` request (2 per 5 seconds) | docs: 50/s unless raised by support; upstream planned to drop it | Melonly | fixed: off by default, `BOT_RATELIMIT_OVERRIDES` for raised limits |
| 13 | The Discord address is hardcoded, so the proxy cannot be pointed at a simulator | code | WelcomerTeam | fixed: `DISCORD_URL`, tested |
| 14 | The rule that gives deletes of messages older than 14 days (and newer than 10 seconds) their own queue never fires: it indexes the full path while looping over its tail, so it compares against the wrong segment | reproduced: a 30 day old message lands in `/messages/!` | davfsa, Melonly | fixed, tested |
| 15 | The 429 the proxy makes up itself sets `x-ratelimit-after`, a header Discord never sends, instead of `X-RateLimit-Reset-After` | code | none | fixed, tested |
| 16 | A node advertises whatever address memberlist guesses, which inside a container can be unreachable from the other nodes | code | DraftBot (first IPv4), PluralKit (configured host) | fixed: `CLUSTER_ADVERTISE_ADDR`, empty keeps upstream behaviour, `auto` takes the address of the host name, then DraftBot's guess, a host is resolved as PluralKit does |
| 17 | The queue sleeps exactly X-RateLimit-Reset-After, but Discord does not always reopen a bucket at the instant it announces: a one request bucket refused a request sent 5.001 s after a Reset-After of 5, with 0.3 s more to wait | bucketmap runs against Discord, twice (scheduled event, reactions) | none (discordgo and arikawa add 250 ms for the same reason) | fixed: 400 ms more whenever a reset was announced, tested |
| 18 | Routes Discord counts in one bucket are queued apart, so they send into it side by side: a channel's edit with its permission overwrites and the guild's channel order, every route of a webhook token, a command's global and guild edits, eighteen families in all. Upstream reads X-RateLimit-Bucket only to log it | bucketmap runs: every pair of routes answering with one bucket and one major value drew on one counter, 41 times out of 41 | davfsa and Melonly learn buckets in their rewrites | fixed: a route answered with a bucket queues under it, per major value; before its first answer it takes the family bucketmap's index gives it, the same on every cluster node; reactions and renames keep their queues, tested |
| 19 | A shared 429 that asks for far longer than the bucket's reset lets the next request through into the same refusal: a second prune within fifteen minutes is refused (30040, 899 s to wait) while the bucket announces a thousand requests left. Discord writes `Retry-After: 1` on every shared refusal and the wait only in the body's `retry_after` | bucketmap runs against Discord | none | fixed: the route holds for the longer of Retry-After and the body's `retry_after`, as a sublimit does, tested |
| 20 | The global limit is spent when a request arrives, not when it leaves: requests that waited in their bucket's queue, or out a global lock, then reach Discord together, more than the limit in one second, and each global 429 locks the bot again. The request that identifies the bot was never counted either | reproduced: with every request spending the global limit as it arrived, a bot saturating it drew a global 429 every second and a half | none | fixed: spent right before each request goes, over a window that slides rather than restarts, the identification included, tested |

## Found reviewing this branch

Numbers go on from the table above. #21 to #23 and part of #29 were introduced by the fixes themselves.

| # | Bug | Evidence | Found in | Status |
|---|---|---|---|---|
| 21 | A learned bucket gathered every interaction callback of the bot in one queue, each click waiting for the one before with three seconds to be answered | reproduced; every callback of a capture carries an `X-RateLimit-Bucket` | none | fixed: callbacks keep a queue each, tested |
| 22 | A learned bucket gathered the deletes of old, fresh and other messages again, undoing #14, and each answer moved the others' queue | reproduced | none | fixed: they keep their queues and teach nothing of the others, tested |
| 23 | A request held by its reserve on the global limit held its whole bucket, ignored its max wait and spent the limit after its client had left; an emptied bucket was slept through, deaf to max waits | reproduced | none | fixed: held aside on both limits, tested |
| 24 | A request that met a queue being swept or evicted was never answered | reproduced | none | fixed, tested |
| 25 | Identifying one bot held the manager's lock: a slow answer stopped every other bot. A failure stopped the bot itself, a 401 left it without an id, and one 401 in normal operation locked it until a restart | reproduced | none | fixed: identified apart, by its token if Discord fails; a refused token is answered 401 for 30 seconds, tested |
| 26 | The sweep dropped queues that still held a request or a bucket | reproduced | none | fixed, tested |
| 27 | A request that left without being answered, its client gone or timed out, was not counted in its bucket | reproduced | none | fixed, tested |
| 28 | Webhook and interaction tokens were written to the log and in error answers | reproduced | none | fixed, tested |
| 29 | In a cluster, each node routed by what it had learned itself, so one bucket could be served by two nodes; a global 429 stopped one node only | reproduced | none | fixed: routed by what all nodes know, the global limit's owner is told, tested |
| 30 | All bearer tokens shared one global limit, and all routes of one token shared one queue | reproduced | none | fixed, tested |
| 31 | With a client that accepts compressed answers, the wait of a shared refusal and unknown webhooks were not read | reproduced | none | fixed: Discord is only asked for gzip, which the proxy reads, tested |
| 32 | On shutdown, waiting requests were cut off rather than answered | reproduced | none | fixed: a 429 to retry, those the global limit holds included, tested |
| 33 | A route found to share a bucket that already had its queue did not tell it what its answer said: an emptied bucket was sent into once more | reproduced | none | fixed: the existing queue takes the strictest of both, tested |
| 34 | A bearer token evicted while it served a request could leave a queue nobody closed | reproduced | none | fixed, tested |
| 35 | When a route's bucket was first learned, the requests already queued went on beside the bucket's new queue: at startup, ten of sixty were refused in a cluster of two | reproduced | none | fixed: they are handed over to the bucket's queue, tested |
| 36 | A request with a body whose client had left while it waited was sent to Discord all the same | reproduced | none | fixed up to 1 MB: larger bodies, those of attached files, are still sent, tested |
| 37 | A webhook's own token being refused locked the bot out for 30 seconds | reproduced | none | fixed: only a refusal of the bot's token does, tested |
| 38 | Under ordinary traffic that never stopped, a held request got no answer once its max wait ran out | reproduced | none | fixed, tested |
| 39 | The limits announced by an answer whose body was cut off were dropped | reproduced | none | fixed, tested |
| 40 | Two connections at most were kept open to Discord, so a burst opened a new one for nearly every request | measured: 182 connections for 200 requests, 18 since | none | fixed, tested |
| 41 | On shutdown, a request waiting on another node was cut off | reproduced | none | fixed: a 429 to retry, tested |
| 42 | `BOT_RATELIMIT_OVERRIDES` ignored a bot written after a space, and a limit of -1 left its requests unanswered | reproduced | none | fixed: spaces are allowed, anything else wrong stops the start, tested |

Smaller ones, each with its test: a body's size is forwarded, a repeated response header keeps all its values, a queue renamed to its bucket keeps what it knew, headers about the connection are not passed on, a redirect goes back to the client, a base URL ending in a slash works, requests between nodes ignore `HTTP_PROXY` and `OUTBOUND_IP`, and the metrics keep a bounded number of routes.

Upstream queues ignore the HTTP method, which makes them coarser than Discord's buckets (`GET` and `POST` on a channel's messages share a queue). That only ever waits more than needed. It holds here until Discord's first answers name the buckets (#18): each then has its queue. Adding then removing a member role stays coordinated: both are one family.

## Measured with bucketmap

[bucketmap](https://github.com/FCAgreatgoals/bucketmap) walks a test guild through every route a bot can reach and reports what each answered and which bucket it fell in. Six runs against Discord in September 2026 found fixes 17 to 19, and a few facts worth keeping in mind:

- Every reaction route shares one bucket per channel, one request every quarter second. The 250 ms pause DraftBot removed matched it; the headers now carry it, and fix 17 covers the reopening lag.
- 57 routes are not limited on their own at all: Discord answers them with a limit of a thousand resetting within a millisecond.
- Some limits never show in headers: channel renames, prune, webhook creations, and webhook messages per channel.
- A shared refusal writes `Retry-After: 1` whatever the wait; the wait is in the body.

Running bucketmap against Discord, then through the proxy, and comparing both reports is how a fix is checked for real.

## Rate limit models

Discord runs some buckets as token buckets and others as fixed windows, which
a capture of real traffic shows: on a token bucket `X-RateLimit-Reset-After`
grows with each request, because it announces the time until the bucket is
full again, not the end of a window.

Upstream sleeps that value once nothing remains. It can only ever wait too
long, never send into the limit, whichever model the bucket follows, and
`TestTokenBucketIsNeverSentIntoTheLimit` replays the captured sequence to keep
it that way. davfsa went further and models token buckets to send again as soon
as one token is back. That is not ported: its detection had no tests, and a
client built on @discordjs/rest waits for the full refill itself anyway, so the
proxy being quicker would not reach it.

## To confirm before changing anything

| Question | Why it is open |
|---|---|
| Do requests without an `Authorization` header share a limit per IP? | The docs say so; no capture shows it on webhooks, so the proxy counts nothing for them, as upstream. |
| Can Discord name one route's bucket differently for two bots? | What is learned of buckets is shared by all bots. If it did, a bot could send once into an emptied bucket. No capture shows it. |
| Do all `GET /users/{id}` share one counter? | No major parameter, so the docs suggest yes, and Melonly assumes it. The capture has no two users within one window. The probe can settle it. |
| Do reactions need a pause after each modify? | DraftBot and PluralKit sleep 250 ms, taken from eris. No capture supports it yet. |
| Does editing a message older than an hour have its own bucket? | davfsa queues it apart (`!1hmsg`) without saying why. The only edit captured was of a fresh message. |

## Fork fixes, one by one

### DraftBot

| Commit | Outcome |
|---|---|
| Use different bucket if it is a PATCH request | covered by #5, which keeps every channel apart, not only PATCH |
| fix: correct global bucket for guilds channels | covered by #6 |
| fix: Add custom AdvertiseAddr for Docker case | #16, configurable rather than always on |
| Fix rate limit issues with reactions | not ported: a 250 ms sleep with no capture behind it, see above |
| ci: update CI to auto publish to registry, ci: update versions | not applicable: DraftBot's own registry |

### davfsa

| Commit | Outcome |
|---|---|
| Fix handling of global ratelimits | #2 |
| properly calculate message delete bucket path | #14 |
| do not merge callback endpoints | already the case upstream |
| Implement sliding window ratelimiting, and its follow-ups | not ported, see "Rate limit models" |
| tracking in transit requests, ALLOW_CONCURRENT_REQUESTS | not ported: a @discordjs/rest client sends one request per bucket at a time |
| `!1hmsg` for edits of messages older than an hour | open question, see above |
| Get scope from correct header, Improve parsing of headers | fixed code davfsa itself had changed; upstream reads both headers correctly |

## Not applicable to upstream

These fix code a fork itself introduced.

- Unbuffered signal channel: upstream already buffers it (davfsa regressed).
- Interaction callbacks merged into one queue: upstream keeps the interaction id (davfsa merged, then reverted).
- Callback local routing matching no path: the routing was added by davfsa.
- Header scope read from `x-ratelimit-global`: an intermediate davfsa state.
- Webhook tokens stripped from interaction routes: upstream already keys them by interaction id, decoded from the token.
