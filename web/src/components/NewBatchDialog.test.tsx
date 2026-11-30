import { act, fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes } from 'react-router'
import App from '../App.tsx'
import type { Row } from '../api/types.ts'
import { fakeServer, json, narrow, type Call } from '../test-server.ts'
import { NewBatchDialog } from './NewBatchDialog.tsx'

afterEach(() => vi.unstubAllGlobals())

function draft(id: number, title: string, more: Partial<Row> = {}): Row {
  return {
    id, project: 'web', title, status: 'draft', needs_you: false, needs: '', needs_you_since: null, stop_reason: '', waiting: '',
    waiting_until: null, pull_request_ready: false, created_at: '2030-01-02T03:00:00Z', batch: null, excerpt: '', image_count: 0, depends_on: [], issue: null, ...more,
  }
}

const DRAFTS: Record<string, Row[]> = {
  web: [
    draft(48, 'Add a dark favicon, item #5 of the old list', { excerpt: 'Use the outline logo.' }),
    draft(51, 'Add the attachments table'),
    draft(54, 'Serve an image with its own type', { excerpt: 'GET /api/images/{id} answers with the bytes.', image_count: 2 }),
  ],
  api: [draft(60, 'Log the slow requests', { project: 'api' })],
  docs: [],
}

const isCreate = (c: Call) => c.method === 'POST' && c.path === '/api/batches'

function serve(create: () => Response = () => json({ id: 9 }, 201)) {
  return fakeServer((c) => {
    if (c.path === '/api/projects') return json({ projects: [{ name: 'web' }, { name: 'api' }, { name: 'docs' }] })
    const drafts = /^\/api\/tasks\?status=draft&batch=none&project=(\w+)$/.exec(c.path)
    if (drafts) return json({ tasks: DRAFTS[drafts[1]] })
    if (isCreate(c)) return create()
    if (c.path === '/api/tasks?needs_you=true') return json({ tasks: [] })
  })
}

async function open(onNewTask = vi.fn(), project?: string) {
  const onClose = vi.fn()
  render(
    <MemoryRouter initialEntries={['/']}>
      <Routes>
        <Route path="/" element={<NewBatchDialog project={project} onClose={onClose} onNewTask={onNewTask} />} />
        <Route path="/batches/:id" element={<p>the batch page</p>} />
      </Routes>
    </MemoryRouter>,
  )
  await screen.findByRole('checkbox', { name: /#48/ })
  return { onClose, onNewTask }
}

const create = () => screen.getByRole('button', { name: 'Create' })
const ticks = () => screen.queryAllByRole('checkbox').map((c) => c.closest('label')!.querySelector('.mono')!.textContent)
const type = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } })

test("the dialog lists the project's free drafts and makes a draft batch of the ticked ones, in their order", async () => {
  const calls = serve()
  await open()
  expect(calls.map((c) => c.path)).toContain('/api/tasks?status=draft&batch=none&project=web')
  expect(ticks()).toEqual(['#48', '#51', '#54'])
  const favicon = screen.getByRole('checkbox', { name: /#48/ }).closest('label')!
  expect(favicon).toHaveTextContent('Add a dark favicon')
  expect(favicon).toHaveTextContent('Use the outline logo.')
  expect(favicon.querySelector('.img-count')).toBeNull()
  expect(screen.getByRole('checkbox', { name: /#54/ }).closest('label')!.querySelector('.img-count')).toHaveTextContent('2')

  expect(create()).toBeDisabled()
  type('Name', 'Image attachments')
  expect(create()).toBeDisabled()
  fireEvent.click(screen.getByRole('checkbox', { name: /#54/ }))
  fireEvent.click(screen.getByRole('checkbox', { name: /#48/ }))
  expect(create()).toBeEnabled()
  type('Name', '   ')
  expect(create()).toBeDisabled()
  type('Name', 'Image attachments')

  fireEvent.click(create())
  expect(await screen.findByText('the batch page')).toBeInTheDocument()
  expect(calls.filter(isCreate).map((c) => c.body)).toEqual([{ project: 'web', name: 'Image attachments', tasks: [48, 54] }])
})

test('the search finds drafts by number and by title, and a ticked draft it hides is still sent', async () => {
  const calls = serve()
  await open()
  fireEvent.click(screen.getByRole('checkbox', { name: /#48/ }))
  const search = screen.getByRole('searchbox')
  fireEvent.change(search, { target: { value: ' IMAGE ' } })
  expect(ticks()).toEqual(['#54'])
  fireEvent.change(search, { target: { value: '#51' } })
  expect(ticks()).toEqual(['#51'])
  fireEvent.change(search, { target: { value: '51' } })
  expect(ticks()).toEqual(['#51'])
  fireEvent.change(search, { target: { value: '#5' } })
  expect(ticks()).toEqual([])
  fireEvent.change(search, { target: { value: 'table' } })
  fireEvent.click(screen.getByRole('checkbox', { name: /#51/ }))
  type('Name', 'Attachments')
  fireEvent.click(create())
  await screen.findByText('the batch page')
  expect(calls.filter(isCreate).map((c) => c.body)).toEqual([{ project: 'web', name: 'Attachments', tasks: [48, 51] }])
})

test("another project reads its own drafts, and only its ticked drafts are sent", async () => {
  const calls = serve()
  await open()
  fireEvent.click(screen.getByRole('checkbox', { name: /#48/ }))
  fireEvent.change(screen.getByLabelText('Project'), { target: { value: 'api' } })
  await screen.findByRole('checkbox', { name: /#60/ })
  expect(ticks()).toEqual(['#60'])
  type('Name', 'Logging')
  expect(create()).toBeDisabled()
  fireEvent.click(screen.getByRole('checkbox', { name: /#60/ }))
  fireEvent.click(create())
  await screen.findByText('the batch page')
  expect(calls.filter(isCreate).map((c) => c.body)).toEqual([{ project: 'api', name: 'Logging', tasks: [60] }])
})

test("a refusal is shown in the form, which keeps what was typed and ticked", async () => {
  const calls = serve(() => json({ error: 'the refusal as served' }, 400))
  await open()
  type('Name', 'Image attachments')
  fireEvent.click(screen.getByRole('checkbox', { name: /#51/ }))
  fireEvent.click(create())
  expect(await screen.findByRole('alert')).toHaveTextContent('the refusal as served')
  expect(screen.getByLabelText('Name')).toHaveValue('Image attachments')
  expect(screen.getByRole('checkbox', { name: /#51/ })).toBeChecked()
  expect(create()).toBeEnabled()
  expect(calls.filter(isCreate)).toHaveLength(1)
})

test('a project with no free draft says so and offers New task in place of Create', async () => {
  serve()
  const onNewTask = vi.fn()
  render(
    <MemoryRouter>
      <NewBatchDialog project="docs" onClose={vi.fn()} onNewTask={onNewTask} />
    </MemoryRouter>,
  )
  const offer = await screen.findByRole('button', { name: 'New task' })
  expect(screen.queryAllByRole('checkbox')).toHaveLength(0)
  expect(screen.queryByRole('button', { name: 'Create' })).toBeNull()
  fireEvent.click(offer)
  expect(onNewTask).toHaveBeenCalledTimes(1)
})

test('on a narrow screen New batch is a page of its own, whose New task opens the new task page', async () => {
  serve()
  narrow(true)
  render(
    <MemoryRouter initialEntries={['/batches/new']}>
      <App />
    </MemoryRouter>,
  )
  expect(await screen.findByRole('heading', { name: 'New batch' })).toBeInTheDocument()
  await screen.findByRole('checkbox', { name: /#48/ })
  fireEvent.change(screen.getByLabelText('Project'), { target: { value: 'docs' } })
  fireEvent.click(await screen.findByRole('button', { name: 'New task' }))
  expect(await screen.findByRole('heading', { name: 'New task' })).toBeInTheDocument()
  await act(async () => {})
  expect(within(screen.getByRole('main')).queryByRole('heading', { name: 'New batch' })).toBeNull()
})

test('Enter makes no batch where Create is not offered, and Enter in the search only searches', async () => {
  const calls = serve()
  const user = userEvent.setup()
  await open()
  await user.type(screen.getByLabelText('Name'), 'Image attachments{Enter}')
  await user.click(screen.getByRole('checkbox', { name: /#48/ }))
  await user.type(screen.getByRole('searchbox'), 'image{Enter}')
  expect(ticks()).toEqual(['#54'])
  await user.selectOptions(screen.getByLabelText('Project'), 'docs')
  await screen.findByRole('button', { name: 'New task' })
  await user.type(screen.getByLabelText('Name'), '{Enter}')
  expect(calls.filter(isCreate)).toEqual([])
})
