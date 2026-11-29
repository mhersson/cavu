import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router'
import App from '../../App.tsx'
import { fakeServer, json, narrow } from '../../test-server.ts'

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

test("the New task tab's page has New batch in its head, which opens New batch's page", async () => {
  vi.useFakeTimers()
  narrow(true)
  fakeServer((c) => {
    if (c.path === '/api/projects') return json({ projects: [{ name: 'web', runnable: true }] })
    if (c.path.startsWith('/api/tasks?')) return json({ tasks: [] })
  })
  render(
    <MemoryRouter initialEntries={['/new']}>
      <App />
    </MemoryRouter>,
  )
  await act(() => vi.advanceTimersByTimeAsync(0))
  const link = within(document.querySelector<HTMLElement>('.page-head')!).getByRole('link', { name: 'New batch' })
  expect(link).toHaveAttribute('href', '/batches/new')
  fireEvent.click(link)
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(screen.getByRole('heading', { level: 1, name: 'New batch' })).toBeInTheDocument()
})
