import assert from 'node:assert/strict'
import { createServer, request } from 'node:http'
import { after, test } from 'node:test'
import { createReference } from '../server.mjs'

const open = []
after(() => { for (const server of open) { server.close(); server.closeAllConnections() } })

const listen = (server) => new Promise((done) => {
    open.push(server)
    server.listen(0, '127.0.0.1', () => done(`http://127.0.0.1:${server.address().port}`))
})

/** A Discord that answers with `answer`, and the reference in front of it. */
async function setup(answer, options = {}) {
    const seen = []
    const discordURL = await listen(createServer(async (req, res) => {
        const chunks = []
        for await (const chunk of req) chunks.push(chunk)
        const call = { method: req.method, url: req.url, headers: req.headers, body: Buffer.concat(chunks) }
        seen.push(call)
        await answer(call, res, seen.length)
    }))
    const server = createReference({ discordURL, ...options })
    return { url: await listen(server), seen, server, discordURL }
}

const call = (url, path, { method = 'GET', headers = {}, body } = {}) => new Promise((done, fail) => {
    const req = request(url + path, { method, headers: { ...headers, ...(body ? { 'content-length': body.length } : {}) } }, async (res) => {
        const chunks = []
        for await (const chunk of res) chunks.push(chunk)
        done({ status: res.statusCode, headers: res.headers, body: Buffer.concat(chunks) })
    })
    req.on('error', fail)
    req.end(body)
})

const limits = (remaining, more = {}) => ({
    'X-RateLimit-Limit': '5', 'X-RateLimit-Remaining': String(remaining), 'X-RateLimit-Reset-After': '1', 'X-RateLimit-Bucket': 'b', ...more
})
const path = '/api/v9/channels/203039963636301824/messages'

test('what the client sent reaches Discord as it was, and the answer comes back whole', async () => {
    const answer = Buffer.from('{"message": "Missing Permissions",  "code": 50013}')
    const { url, seen } = await setup((_, res) => {
        res.writeHead(403, { ...limits(4), 'Content-Type': 'application/json', 'Set-Cookie': ['a=1', 'b=2'], Via: '1.1 google' })
        res.end(answer)
    })
    const body = Buffer.concat([Buffer.from('--x\r\nContent-Disposition: form-data; name="files[0]"; filename="a"\r\n\r\n'), Buffer.alloc(3 << 20, 1), Buffer.from('\r\n--x--\r\n')])
    const headers = {
        authorization: 'Bot secret', 'content-type': 'multipart/form-data; boundary=x', 'x-audit-log-reason': 'caf%C3%A9',
        'user-agent': 'DiscordBot (test, 1)', 'x-ratelimit-reserve': '30'
    }
    const got = await call(url, `${path}?a=%20&a=2`, { method: 'POST', headers, body })
    assert.equal(seen[0].url, `${path}?a=%20&a=2`)
    assert.ok(seen[0].body.equals(body))
    for (const name of ['authorization', 'content-type', 'x-audit-log-reason', 'user-agent']) assert.equal(seen[0].headers[name], headers[name])
    assert.equal(seen[0].headers['x-ratelimit-reserve'], undefined)
    assert.deepEqual(Object.keys(seen[0].headers).filter((name) => name.startsWith('x-proxy')), [])
    assert.equal(got.status, 403)
    assert.ok(got.body.equals(answer))
    assert.deepEqual(got.headers['set-cookie'], ['a=1', 'b=2'])
    assert.equal(got.headers.via, '1.1 google')
    assert.equal(got.headers['x-ratelimit-remaining'], '4')
    assert.equal(got.headers['x-proxy-sent'], 'true')
})

test('an emptied bucket is refused here, for its token alone', async () => {
    const { url, seen } = await setup((_, res) => res.writeHead(200, limits(0)).end('{}'))
    const as = (token) => call(url, path, { headers: { authorization: `Bot ${token}` } })
    // The library starts a new count when it learns a bucket: one more goes.
    assert.equal((await as('a')).status, 200)
    assert.equal((await as('a')).status, 200)
    const refused = await as('a')
    assert.equal(refused.status, 429)
    assert.equal(refused.headers['x-proxy-sent'], 'false')
    assert.equal(refused.headers['x-proxy-reason'], 'route')
    assert.ok(JSON.parse(refused.body).retry_after > 0.5)
    assert.equal((await as('b')).status, 200)
    assert.equal(seen.length, 3)
})

test('a 429 of Discord comes back as Discord wrote it', async () => {
    const body = '{"message":"The resource is being rate limited.","retry_after":899.1,"global":false,"code":30040}'
    const { url } = await setup((_, res) => res.writeHead(429, limits(999, { 'Retry-After': '1', 'X-RateLimit-Scope': 'shared' })).end(body))
    const got = await call(url, path, { headers: { authorization: 'Bot a' } })
    assert.equal(got.status, 429)
    assert.equal(got.body.toString(), body)
    assert.equal(got.headers['x-ratelimit-scope'], 'shared')
    assert.equal(got.headers['x-proxy-sent'], 'true')
})

test('the global limit is counted per token and refused here', async () => {
    const { url, seen } = await setup((_, res) => res.writeHead(200).end('{}'), { globalLimit: 5 })
    const all = await Promise.all(Array.from({ length: 8 }, (_, i) => call(url, `/api/v10/channels/20303996363630182${i}`, { headers: { authorization: 'Bot a' } })))
    const refused = all.filter((r) => r.status === 429)
    assert.equal(refused.length, 3)
    assert.ok(refused.every((r) => r.headers['x-proxy-reason'] === 'global' && JSON.parse(r.body).global))
    assert.equal(seen.length, 5)
})

test('requests of one bucket go one at a time, and say how long they waited', async () => {
    const { url } = await setup(async (_, res) => { await new Promise((r) => setTimeout(r, 80)); res.writeHead(200, limits(4)).end('{}') })
    const all = await Promise.all([1, 2].map(() => call(url, path, { method: 'POST', headers: { authorization: 'Bot a' }, body: Buffer.from('{}') })))
    const waits = all.map((r) => Number(r.headers['x-proxy-wait-ms'])).sort((a, b) => a - b)
    assert.ok(waits[0] < 40 && waits[1] > 60, `waits ${waits}`)
    assert.ok(all.some((r) => r.headers['x-proxy-reason'] === 'queue'))
})

test('statuses, tokens and interactions go through', async () => {
    const { url, seen } = await setup((c, res) => res.writeHead(c.url.includes('callback') ? 204 : c.headers.authorization ? 401 : 500, limits(0)).end())
    for (let i = 0; i < 3; i++) assert.equal((await call(url, `/api/v10/users/@me/${i}`, { headers: { authorization: 'Bearer x' } })).status, 401)
    assert.equal(seen[2].headers.authorization, 'Bearer x')
    const clicks = await Promise.all(Array.from({ length: 20 }, (_, i) => call(url, `/api/v10/interactions/2030399636363018${10 + i}/tok/callback`, { method: 'POST', body: Buffer.from('{"type":6}') })))
    assert.ok(clicks.every((r) => r.status === 204 && r.headers['x-proxy-sent'] === 'true'))
    assert.equal(seen.at(-1).headers.authorization, undefined)
    assert.equal((await call(url, '/api/v10/gateway')).status, 500)
})

test('tokens kept are bounded', async () => {
    const { url, server } = await setup((_, res) => res.writeHead(204).end(), { maxInstances: 3 })
    for (let i = 0; i < 10; i++) await call(url, '/api/v10/gateway', { headers: { authorization: `Bot ${i}` } })
    assert.equal(server.instances.size, 3)
    assert.ok([...server.instances.keys()].every((key) => !key.startsWith('Bot')))
})

test('a Discord that is slow or down is told apart', async () => {
    const slow = await setup(() => {}, { timeout: 100 })
    assert.equal((await call(slow.url, '/api/v10/gateway')).status, 504)
    const down = createReference({ discordURL: 'http://127.0.0.1:1' })
    const got = await call(await listen(down), '/api/v10/gateway')
    assert.equal(got.status, 502)
    assert.equal(got.headers['x-proxy-sent'], 'false')
    const cut = await setup((_, res) => res.destroy())
    const lost = await call(cut.url, '/api/v10/gateway')
    assert.equal(lost.status, 502)
    assert.equal(lost.headers['x-proxy-sent'], 'true')
})

test('a client that leaves cancels its request', async () => {
    let closed
    const left = new Promise((r) => { closed = r })
    const { url } = await setup((_, res) => { res.on('close', closed) })
    const req = request(url + path, { headers: { authorization: 'Bot a' } }).on('error', () => {})
    req.end()
    setTimeout(() => req.destroy(), 100)
    await left
})
