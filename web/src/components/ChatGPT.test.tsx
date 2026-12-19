import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { useState } from 'react'
import type { ChatGPTAccount } from '../api/types.ts'
import { fakeServer, json } from '../test-server.ts'
import ChatGPT from './ChatGPT.tsx'
import { useChatGPT } from './useChatGPT.ts'

beforeEach(() => vi.useFakeTimers())
afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.unstubAllGlobals()
  Reflect.deleteProperty(navigator, 'clipboard')
})

const url = 'https://login.example.invalid/authorize?state=secret'
const label = 'other@example.com'
const idle = { state: 'disconnected' } as const
const tick = (ms = 0) => act(() => vi.advanceTimersByTimeAsync(ms))

function Pending({ ms = 300_000 }) {
  const [account, setAccount] = useState<ChatGPTAccount>(() => ({
    ...idle, attempt: { id: 'abc', url, expires_at: new Date(Date.now() + ms).toISOString() },
  }))
  return <ChatGPT {...useChatGPT(account, setAccount)} />
}

test('copy requires a click and falls back to selecting the private address', async () => {
  const writeText = vi.fn().mockRejectedValueOnce(new Error())
  Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
  render(<Pending />)
  const field = screen.getByDisplayValue(url) as HTMLInputElement
  expect(writeText).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole('button', { name: 'Copy address' }))
  await tick()
  expect(writeText).toHaveBeenCalledWith(url)
  expect(field).toHaveFocus()
  expect([field.selectionStart, field.selectionEnd]).toEqual([0, url.length])
})

test('cancellation aborts an outstanding read and ignores a late candidate', async () => {
  let resolve!: (r: Response) => void
  const promise = new Promise<Response>((r) => { resolve = r })
  const calls = fakeServer((c) => c.method === 'GET' ? promise : json({ chatgpt: idle }))
  render(<Pending />)
  await tick(2000)
  expect(calls[0].signal?.aborted).toBe(false)
  fireEvent.click(screen.getByRole('button', { name: 'Cancel sign-in' }))
  await tick()
  expect(calls[0].signal?.aborted).toBe(true)
  expect(calls[1].body).toEqual({ chatgpt: { action: 'cancel', attempt: 'abc' } })
  expect(calls[1].headers.get('X-CAVU-CSRF')).toBe('1')
  resolve(json({ chatgpt: { ...idle, attempt: { id: 'abc', candidate: label } } }))
  await tick(10_000)
  expect(calls).toHaveLength(2)
  expect(screen.queryByDisplayValue(url)).toBeNull()
  expect(screen.queryByText(label)).toBeNull()
})

test('the private address disappears during exchange and another tab cannot replace the pending attempt', async () => {
  const expires_at = new Date(Date.now() + 300_000).toISOString()
  const next = [{ expires_at, id: 'abc' }, { expires_at, id: 'def', candidate: label }]
  const calls = fakeServer(() => json({ chatgpt: { ...idle, attempt: next.shift() } }))
  render(<Pending />)
  await tick(2000)
  expect(screen.queryByDisplayValue(url)).toBeNull()
  expect(screen.getByRole('button', { name: 'Cancel sign-in' })).toBeEnabled()
  await tick(2000)
  expect(screen.queryByText(label)).toBeNull()
  expect(screen.getByRole('alert')).toBeInTheDocument()
  await tick(10_000)
  expect(calls.map((c) => [c.method, c.path])).toEqual([['GET', '/api/settings'], ['GET', '/api/settings']])
})

test('the server decides expiry when the browser clock is ahead', async () => {
  const calls = fakeServer(() => json({ chatgpt: idle }))
  render(<Pending ms={-300_000} />)
  await tick(1000)
  expect(screen.getByRole('button', { name: 'Cancel sign-in' })).toBeEnabled()
  await tick(1000)
  expect(calls).toHaveLength(1)
  expect(screen.queryByDisplayValue(url)).toBeNull()
})

test.each(['expiry', 'unmount'])('%s aborts a stalled read and stops polling', async (reason) => {
  const calls = fakeServer(() => new Promise<Response>(() => {}))
  const page = render(<Pending ms={5000} />)
  await tick(2000)
  if (reason === 'unmount') page.unmount()
  await tick(7 * 60_000)
  expect(calls).toHaveLength(1)
  expect(calls[0].signal?.aborted).toBe(true)
  expect(screen.queryByDisplayValue(url)).toBeNull()
  if (reason === 'expiry') expect(screen.getByRole('button', { name: 'Continue with ChatGPT' })).toBeEnabled()
})
