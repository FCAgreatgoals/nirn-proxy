// A Discord proxy whose limits are those of @discordjs/rest, set to refuse
// rather than wait. nirn-proxy's telemetry mode runs in front of it: see
// ../docs/TELEMETRY.md for the X-Proxy-* headers it answers with.
//
// The library only decides when a request may go. What goes to Discord is what
// the client sent, byte for byte, and what comes back is what Discord said.

import { AsyncLocalStorage } from 'node:async_hooks'
import { createHash } from 'node:crypto'
import { createServer, STATUS_CODES } from 'node:http'
import { REST } from '@discordjs/rest'
import { Agent, Headers, request as send } from 'undici'

// Headers of one connection, not of the request, and those meant for nirn.
const DROPPED = new Set([
    'connection', 'keep-alive', 'proxy-authenticate', 'proxy-authorization', 'te', 'trailer', 'transfer-encoding',
    'upgrade', 'host', 'content-length', 'expect', 'x-ratelimit-reserve', 'x-ratelimit-reserve-max-wait'
])

// A wait shorter than this is the time the library takes, not a hold.
const HELD_FROM_MS = 2

/** Follows each request through the library, whose hooks do not say which one they are about. */
const current = new AsyncLocalStorage()

function forwarded(raw) {
    const kept = []
    for (let i = 0; i < raw.length; i += 2)
        if (!DROPPED.has(raw[i].toLowerCase())) kept.push(raw[i], raw[i + 1])
    return kept
}

async function readBody(req, limit) {
    const chunks = []
    let size = 0
    for await (const chunk of req) {
        size += chunk.length
        if (size > limit) throw Object.assign(new Error('Request body too large'), { status: 413 })
        chunks.push(chunk)
    }
    return Buffer.concat(chunks)
}

/** Failures from before anything was sent. */
const NOT_CONNECTED = new Set(['ECONNREFUSED', 'ENOTFOUND', 'EAI_AGAIN', 'EHOSTUNREACH', 'ENETUNREACH', 'UND_ERR_CONNECT_TIMEOUT'])

/** The part of a body the library reads: whether a channel edit is a rename. */
function bodyForLibrary(method, route, body) {
    if (method !== 'PATCH' || !/^\/channels\/\d+$/.test(route) || body.length > 1 << 20) return undefined
    try {
        return JSON.parse(body.toString())
    } catch {
        return undefined
    }
}

export function createReference({
    discordURL = 'https://discord.com', globalLimit = 50, timeout = 15_000, maxInstances = 1000,
    maxBody = 100 * 1024 * 1024
} = {}) {
    const agent = new Agent({ connections: 256 })

    // Sends the client's own request in place of the one the library built.
    async function makeRequest(_url, { signal }) {
        const call = current.getStore()
        call.sentAt = performance.now()
        const res = await send(discordURL + call.path, {
            method: call.method, headers: call.headers, body: call.body.length > 0 ? call.body : null,
            signal, dispatcher: agent, responseHeaders: 'raw', headersTimeout: 0, bodyTimeout: 0
        })
        const body = Buffer.from(await res.body.arrayBuffer())
        const headers = new Headers()
        const raw = []
        for (const [name, value] of pairs(res.headers)) {
            headers.append(name, value)
            raw.push([name, value])
        }
        call.answer = { status: res.statusCode, headers: raw, body }
        return {
            status: res.statusCode, statusText: STATUS_CODES[res.statusCode] ?? '',
            ok: res.statusCode >= 200 && res.statusCode < 300, headers, body: null, bodyUsed: false,
            // Only read to build an error nobody looks at; it may be compressed.
            json: async () => ({ message: '', code: 0 }), text: async () => '', arrayBuffer: async () => new ArrayBuffer(0)
        }
    }

    // The library counts buckets and the global limit per instance: one per
    // token, the least recently used first to go.
    const instances = new Map()

    function instanceOf(authorization) {
        const key = createHash('sha256').update(authorization).digest('base64')
        let entry = instances.get(key)
        if (entry) {
            instances.delete(key)
        } else {
            entry = {
                active: 0,
                rest: new REST({
                    retries: 0, globalRequestsPerSecond: globalLimit, timeout, makeRequest,
                    rejectOnRateLimit: (data) => {
                        current.getStore().limit = data
                        return true
                    }
                })
            }
            for (const [old, { active, rest }] of instances) {
                if (instances.size < maxInstances) break
                if (active > 0) continue
                rest.clearHashSweeper()
                rest.clearHandlerSweeper()
                instances.delete(old)
            }
        }
        instances.set(key, entry)
        return entry
    }

    async function handle(req, res) {
        const receivedAt = performance.now()
        if (req.url === '/healthz') return void res.writeHead(200).end()

        const gone = new AbortController()
        res.on('close', () => res.writableFinished || gone.abort())
        const url = new URL(req.url, 'http://localhost')
        const call = { method: req.method, path: req.url, headers: forwarded(req.rawHeaders) }

        const report = (sent, reason) => {
            const until = call.sentAt ?? performance.now()
            const wait = Math.max(0, until - call.readAt)
            res.setHeader('X-Proxy-Sent', String(sent))
            res.setHeader('X-Proxy-Wait-Ms', wait.toFixed(1))
            const why = reason ?? (wait >= HELD_FROM_MS ? 'queue' : undefined)
            if (why) res.setHeader('X-Proxy-Reason', why)
        }
        const own = (status, message, headers = {}, more = {}) => {
            res.writeHead(status, { 'Content-Type': 'application/json', 'Generated-By-Proxy': 'true', ...headers })
            res.end(JSON.stringify({ message, code: 0, ...more }))
        }

        call.readAt = receivedAt
        try {
            call.body = await readBody(req, maxBody)
        } catch (error) {
            if (!gone.signal.aborted) own(error.status ?? 400, error.message)
            return
        }
        call.readAt = performance.now()

        const route = url.pathname.replace(/^\/api(\/v\d+)?(?=\/)/, '')
        const entry = instanceOf(req.headers.authorization ?? '')
        entry.active++
        let failure
        try {
            await current.run(call, () => entry.rest.queueRequest({
                method: req.method, fullRoute: route, body: bodyForLibrary(req.method, route, call.body),
                // The client's own Authorization is among its headers.
                auth: false, signal: gone.signal
            }))
        } catch (error) {
            // Whatever Discord answered is passed on as it is; the library
            // makes errors of refusals.
            failure = error
        } finally {
            entry.active--
        }
        if (gone.signal.aborted) return

        if (call.answer) {
            const { status, headers, body } = call.answer
            report(true)
            res.statusCode = status
            const values = new Map()
            for (const [name, value] of headers) {
                const key = name.toLowerCase()
                if (key === 'content-length' ? req.method !== 'HEAD' : DROPPED.has(key)) continue
                if (!values.has(key)) values.set(key, [name, []])
                values.get(key)[1].push(value)
            }
            for (const [name, list] of values.values()) res.setHeader(name, list.length === 1 ? list[0] : list)
            res.end(body)
        } else if (call.limit) {
            const seconds = Math.max(0, call.limit.retryAfter) / 1000
            report(false, call.limit.global ? 'global' : 'route')
            own(429, 'You are being rate limited.', {
                'Retry-After': String(seconds),
                'X-RateLimit-Scope': 'user'
            }, { retry_after: seconds, global: call.limit.global })
        } else if (failure?.name === 'AbortError') {
            report(true)
            own(504, 'Discord did not answer in time.')
        } else {
            // Once connected, Discord may have counted it even if it said nothing.
            report(call.sentAt !== undefined && !NOT_CONNECTED.has(failure?.code), 'other')
            console.error(`${req.method} ${REST.generateRouteData(route, req.method).bucketRoute}: ${failure?.code ?? failure?.name}`)
            own(502, 'Discord could not be reached.')
        }
    }

    const server = createServer((req, res) => {
        handle(req, res).catch((error) => {
            console.error(error?.name, error?.code ?? '')
            if (!res.headersSent) res.writeHead(500)
            res.end()
        })
    })
    server.instances = instances
    server.on('close', () => agent.close())
    return server
}

/** undici gives raw headers as a flat list. */
function* pairs(raw) {
    for (let i = 0; i < raw.length; i += 2) yield [raw[i], raw[i + 1]]
}

if (process.argv[1] && import.meta.filename === process.argv[1]) {
    const number = (name, fallback) => {
        const value = Number(process.env[name] || fallback)
        if (!Number.isFinite(value) || value <= 0) throw new Error(`${name} must be a number above 0`)
        return value
    }
    const { origin } = new URL(process.env.DISCORD_URL || 'https://discord.com')
    const server = createReference({
        discordURL: origin, globalLimit: number('GLOBAL_LIMIT', 50), timeout: number('REQUEST_TIMEOUT', 15_000),
        maxInstances: number('MAX_TOKENS', 1000), maxBody: number('MAX_BODY_BYTES', 100 * 1024 * 1024)
    })
    server.listen(number('PORT', 8080), process.env.BIND_IP || '0.0.0.0', () => console.log(`Reference proxy to ${origin} on port ${server.address().port}`))
    for (const signal of ['SIGINT', 'SIGTERM']) process.once(signal, () => server.close())
}
