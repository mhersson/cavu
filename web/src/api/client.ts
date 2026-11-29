import type { Batch, BatchRow, Status } from './types.ts'

export class ApiError extends Error {
  status: number

  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

let unauthorized: () => void = () => {}
let redirected: () => void = () => {}

// One handler, replaced by a later call.
export function onUnauthorized(handler: () => void) {
  unauthorized = handler
}

// One handler, replaced by a later call.
export function onRedirect(handler: () => void) {
  redirected = handler
}

// A file or a blob is sent as it is, under its own type; any other body as JSON.
export async function api<T>(method: string, path: string, body?: unknown, options: { keepalive?: boolean; signal?: AbortSignal } = {}): Promise<T> {
  const headers: Record<string, string> = {}
  const raw = body instanceof Blob
  if (body !== undefined) headers['Content-Type'] = raw ? body.type || 'application/octet-stream' : 'application/json'
  if (method !== 'GET' && method !== 'HEAD') headers['X-CAVU-CSRF'] = '1'
  const res = await fetch('/api' + path, {
    method,
    headers,
    credentials: 'same-origin',
    // With the default follow, the page's policy refuses a redirect to another origin and fetch fails as if offline.
    redirect: 'manual',
    keepalive: options.keepalive,
    signal: options.signal,
    body: raw ? body : body === undefined ? undefined : JSON.stringify(body),
  })
  if (res.type === 'opaqueredirect') {
    redirected()
    throw new ApiError(0, 'Access to this page has ended. Reload to sign in again.')
  }
  if (res.status === 204) return undefined as T
  if (res.status >= 400) {
    // A refused sign-in is the sign-in page's to show.
    if (res.status === 401 && !(method === 'POST' && path === '/auth/login')) unauthorized()
    let message = res.statusText || `HTTP ${res.status}`
    try {
      const e = (await res.json()) as { error?: unknown }
      if (typeof e.error === 'string') message = e.error
    } catch {
      // the body is not the server's JSON
    }
    throw new ApiError(res.status, message)
  }
  return (await res.json()) as T
}

// The batches with any of the statuses, of one project or of all; with a limit, only that many of the newest.
export const listBatches = (statuses: Status[], project = '', limit = 0) =>
  api<{ batches: BatchRow[] }>('GET', '/batches?status=' + statuses.join(',') + (limit ? `&order=newest&limit=${limit}` : '') +
    (project ? '&project=' + encodeURIComponent(project) : ''))
    .then((r) => r.batches)

export const getBatch = (id: number) => api<Batch>('GET', `/batches/${id}`)

export const createBatch = (b: { project: string; name: string; tasks: number[]; start?: boolean }) => api<Batch>('POST', '/batches', b)

// A write takes the batch as it was read, so the server can refuse it when the batch has changed since.
type Read = { id: number; version: number }

export const editBatch = (b: Read, change: { name?: string; tasks?: number[] }) =>
  api<Batch>('PATCH', `/batches/${b.id}`, { version: b.version, ...change })

export type BatchAction = 'start' | 'skip' | 'finish' | 'cancel' | 'delete'

// A delete answers nothing.
export const actOnBatch = <A extends BatchAction>(b: Read, action: A) =>
  api<A extends 'delete' ? undefined : Batch>('POST', `/batches/${b.id}/actions`, { action, version: b.version })
