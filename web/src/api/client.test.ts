import { redirected } from '../test-server.ts'
import { ApiError, actOnBatch, api, createBatch, editBatch, getBatch, listBatches, onRedirect, onUnauthorized } from './client.ts'

function fakeServer(status: number, body?: unknown) {
  const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
    status === 204
      ? new Response(null, { status })
      : new Response(JSON.stringify(body), { status, statusText: 'Status text' }),
  )
  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

function headersOf(fetchMock: ReturnType<typeof fakeServer>) {
  return new Headers(fetchMock.mock.calls[0][1]?.headers)
}

afterEach(() => {
  vi.unstubAllGlobals()
  onUnauthorized(() => {})
  onRedirect(() => {})
})

test('client follows no redirect, on a read or a write', async () => {
  const read = fakeServer(200, {})
  await api('GET', '/tasks')
  expect(read.mock.calls[0][1]?.redirect).toBe('manual')

  const write = fakeServer(200, {})
  await api('POST', '/tasks', { title: 'x' })
  expect(write.mock.calls[0][1]?.redirect).toBe('manual')
})

test('a redirect calls its own handler and the caller gets an error', async () => {
  const redirect = vi.fn()
  const unauthorized = vi.fn()
  onRedirect(redirect)
  onUnauthorized(unauthorized)
  vi.stubGlobal('fetch', vi.fn(async () => redirected()))
  const err = await api('GET', '/tasks').catch((e: unknown) => e)
  expect(err).toBeInstanceOf(ApiError)
  expect(err).toMatchObject({ status: 0 })
  expect(redirect).toHaveBeenCalledTimes(1)
  expect(unauthorized).not.toHaveBeenCalled()

  fakeServer(401, { error: 'sign in' })
  await expect(api('GET', '/tasks')).rejects.toMatchObject({ status: 401 })
  expect(unauthorized).toHaveBeenCalledTimes(1)
  expect(redirect).toHaveBeenCalledTimes(1)
})

test('client sends the CSRF header on a write and not on a read', async () => {
  const read = fakeServer(200, {})
  await api('GET', '/tasks')
  expect(read.mock.calls[0][0]).toBe('/api/tasks')
  expect(headersOf(read).has('X-CAVU-CSRF')).toBe(false)

  const write = fakeServer(200, {})
  await api('POST', '/tasks', { title: 'x' })
  expect(headersOf(write).get('X-CAVU-CSRF')).toBeTruthy()
  expect(headersOf(write).get('Content-Type')).toBe('application/json')
  const init = write.mock.calls[0][1]
  expect(init?.body).toBe('{"title":"x"}')
  expect(init?.credentials).toBe('same-origin')

  const del = fakeServer(204)
  await expect(api('DELETE', '/projects/1')).resolves.toBeUndefined()
  expect(headersOf(del).get('X-CAVU-CSRF')).toBeTruthy()
})

test('a file is sent as itself under its own type, and a signal ends the request', async () => {
  const write = fakeServer(201, {})
  const file = new File(['png'], 'shot.png', { type: 'image/png' })
  const ends = new AbortController()
  await api('POST', '/tasks/7/images?name=shot.png', file, { signal: ends.signal })
  const init = write.mock.calls[0][1]
  expect(init?.body).toBe(file)
  expect(headersOf(write).get('Content-Type')).toBe('image/png')
  expect(headersOf(write).get('X-CAVU-CSRF')).toBeTruthy()
  expect(init?.signal).toBe(ends.signal)

  const untyped = fakeServer(201, {})
  await api('POST', '/tasks/7/images?name=shot', new Blob(['png']))
  expect(headersOf(untyped).get('Content-Type')).toBe('application/octet-stream')
})

test('the batch calls ask the routes for batches, and every write sends the version read', async () => {
  const read = { id: 4, version: 7 }
  const cases: [() => Promise<unknown>, string, string, unknown][] = [
    [() => listBatches(['draft', 'running']), 'GET', '/api/batches?status=draft,running', undefined],
    [() => listBatches(['done'], 'web site'), 'GET', '/api/batches?status=done&project=web%20site', undefined],
    [() => getBatch(4), 'GET', '/api/batches/4', undefined],
    [() => createBatch({ project: 'web', name: 'Images', tasks: [3, 1], start: true }), 'POST', '/api/batches', { project: 'web', name: 'Images', tasks: [3, 1], start: true }],
    [() => editBatch(read, { name: 'Pictures', tasks: [1, 3] }), 'PATCH', '/api/batches/4', { version: 7, name: 'Pictures', tasks: [1, 3] }],
    [() => actOnBatch(read, 'skip'), 'POST', '/api/batches/4/actions', { action: 'skip', version: 7 }],
  ]
  for (const [call, method, path, body] of cases) {
    const server = fakeServer(200, {})
    await call()
    const [url, init] = server.mock.calls[0]
    expect([url, init?.method]).toEqual([path, method])
    expect(init?.body === undefined ? undefined : JSON.parse(init.body as string)).toEqual(body)
  }

  fakeServer(200, { batches: [{ id: 4 }] })
  await expect(listBatches(['running'])).resolves.toEqual([{ id: 4 }])
  const removed = fakeServer(204)
  await expect(actOnBatch(read, 'delete')).resolves.toBeUndefined()
  expect(JSON.parse(removed.mock.calls[0][1]?.body as string)).toEqual({ action: 'delete', version: 7 })
})

test("client throws the server's line", async () => {
  fakeServer(400, { error: 'title is required' })
  const err = await api('POST', '/tasks', {}).catch((e: unknown) => e)
  expect(err).toBeInstanceOf(ApiError)
  expect(err).toMatchObject({ status: 400, message: 'title is required' })

  fakeServer(502, undefined)
  const plain = await api('GET', '/tasks').catch((e: unknown) => e)
  expect(plain).toMatchObject({ status: 502, message: 'Status text' })
})

test('client names the status when a non-JSON body comes with no status text', async () => {
  vi.stubGlobal('fetch', vi.fn(async () => new Response('<html>Bad Gateway</html>', { status: 502 })))
  await expect(api('GET', '/tasks')).rejects.toMatchObject({ status: 502, message: 'HTTP 502' })
})

test('a 401 calls the registered handler', async () => {
  const handler = vi.fn()
  onUnauthorized(handler)
  fakeServer(401, { error: 'sign in' })
  await expect(api('GET', '/tasks')).rejects.toMatchObject({ status: 401 })
  expect(handler).toHaveBeenCalledTimes(1)

  fakeServer(401, { error: 'wrong name or password' })
  await expect(api('POST', '/auth/login', {})).rejects.toMatchObject({ status: 401 })
  expect(handler).toHaveBeenCalledTimes(1)
})
