import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router'
import App from '../../App.tsx'
import type { Batch, BatchMark, BatchRow, Row, Status, Task } from '../../api/types.ts'
import { clock, duration } from '../../components/time.ts'
import { FakeEventSource, fakeServer, json, narrow, type Call } from '../../test-server.ts'

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

function row(id: number, status: Status, more: Partial<Row> = {}): Row {
  return {
    id,
    project: 'web',
    title: `Task ${id}`,
    status,
    needs_you: false,
    needs: '',
    needs_you_since: null,
    stop_reason: '',
    waiting: '',
    waiting_until: null,
    pull_request_ready: false,
    created_at: '2030-01-02T03:00:00Z',
    batch: null,
    excerpt: '',
    image_count: 0,
    depends_on: [],
    issue: null,
    ...more,
  }
}

// A batch of the tasks with the ids, each with its mark; its row and its view.
function batch(id: number, status: Status, tasks: [number, BatchMark][], more: Partial<BatchRow> = {}): Batch {
  const name = `Batch ${id}`
  const b: BatchRow = {
    id, project: 'web', name, status, version: 1, size: tasks.length, verified: tasks.filter(([, m]) => m === 'verified').length,
    marks: tasks.map(([, m]) => m), needs_you: false, needs: '', needs_you_since: null, needs_task: null, needs_position: null,
    stop_reason: '', task_ids: tasks.map(([t]) => t), waiting: '', pull_request_ready: false, created_at: '2030-01-02T03:00:00Z',
    started_at: status === 'draft' ? null : '2030-01-02T04:00:00Z', ...more,
  }
  return {
    ...b,
    tasks: tasks.map(([t, mark], i) => ({
      ...row(t, mark === 'verified' ? 'in_review' : mark === 'waiting' ? 'draft' : mark, { batch: { id, name, position: i + 1, size: tasks.length } }),
      mark,
      duration_ms: mark === 'waiting' || mark === 'draft' ? 0 : 60000 * (i + 1),
    })),
    complete: false, pull_request: null, branch: '', duration_ms: 0, cost_estimate_usd: 0, cost_missing_sessions: 0,
    can: { edit: false, rename: false, start: false, skip: false, finish: false, cancel: false, delete: false },
  }
}

const open = '/api/tasks?status=draft,queued,running,blocked,in_review&batch=none'
const listReads = (calls: Call[]) => calls.filter((c) => c.method === 'GET' && c.path.startsWith('/api/tasks?status='))
const batchReads = (calls: Call[]) => calls.filter((c) => c.method === 'GET' && c.path.startsWith('/api/batches'))

// The server answers from world, which a test changes between reads: a task or a batch is listed under the statuses a
// request names, and the tasks of batches are in every task list that does not leave them out. While down, a batch's
// view is refused. A task's own view is in views, and a write is write's to answer.
type World = { tasks: Row[]; batches?: Batch[]; down?: boolean; views?: Record<number, Task>; write?: (c: Call) => Response }
function serve(world: World) {
  return fakeServer((c) => {
    if (c.path === '/api/projects') return json({ projects: [{ id: 1, name: 'web' }, { id: 2, name: 'api' }] })
    if (c.method !== 'GET') return world.write?.(c)
    const own = /^\/api\/tasks\/(\d+)$/.exec(c.path)
    if (own) return world.views?.[Number(own[1])] ? json(world.views[Number(own[1])]) : undefined
    if (c.path === '/api/tasks?needs_you=true') return json({ tasks: [] }) // the frame's count
    const view = /^\/api\/batches\/(\d+)$/.exec(c.path)
    if (view && world.down) return json({ error: 'the server is restarting' }, 502)
    const found = view && world.batches?.find((b) => b.id === Number(view[1]))
    if (found) return json(found)
    const q = new URL(c.path, 'http://x').searchParams
    const kept = <T extends { status: Status; project: string }>(list: T[]) =>
      list.filter((r) => q.get('status')!.split(',').includes(r.status) && (!q.get('project') || r.project === q.get('project')))
    if (c.path.startsWith('/api/batches?')) return json({ batches: kept(world.batches ?? []) })
    if (!c.path.startsWith('/api/tasks?')) return undefined
    const members = (world.batches ?? []).flatMap((b) => b.tasks)
    return json({ tasks: kept([...world.tasks, ...(q.get('batch') === 'none' ? [] : members)]) })
  })
}

async function show(path = '/board') {
  vi.useFakeTimers()
  narrow(false)
  render(
    <MemoryRouter initialEntries={[path]}>
      <App />
    </MemoryRouter>,
  )
  await act(() => vi.advanceTimersByTimeAsync(0))
}

const group = (name: string) => screen.getByRole('region', { name })
const taskLinks = (name: string) => within(group(name)).queryAllByRole('link').filter((l) => l.getAttribute('href')!.startsWith('/tasks/'))
const titles = (name: string) => taskLinks(name).map((l) => within(l).getByText(/^Task \d+$/).textContent)

test('each task is in the group of its status as served', async () => {
  serve({
    tasks: [row(1, 'running'), row(2, 'draft'), row(3, 'running'), row(4, 'in_review'), row(5, 'blocked'), row(6, 'queued')],
  })
  await show()
  expect(screen.getAllByRole('region').map((el) => el.getAttribute('aria-label'))).toEqual(['running', 'queued', 'blocked', 'in_review', 'draft'])
  expect(titles('draft')).toEqual(['Task 2'])
  expect(titles('queued')).toEqual(['Task 6'])
  expect(titles('running')).toEqual(['Task 1', 'Task 3'])
  expect(titles('blocked')).toEqual(['Task 5'])
  expect(titles('in_review')).toEqual(['Task 4'])
  expect(within(group('running')).getByRole('link', { name: /Task 3/ })).toHaveAttribute('href', '/tasks/3')
  expect(within(group('running')).getByRole('heading')).toHaveTextContent('2')
})

test('the board asks for finished tasks and batches only when ticked', async () => {
  const calls = serve({
    tasks: [row(1, 'running'), row(2, 'done'), row(3, 'cancelled')],
    batches: [batch(8, 'done', [[81, 'verified']]), batch(9, 'cancelled', [[91, 'verified']])],
  })
  await show()
  expect(listReads(calls).map((c) => c.path)).toEqual([open])
  expect(batchReads(calls).map((c) => c.path)).toEqual(['/api/batches?status=draft,queued,running,blocked,in_review'])
  expect(screen.queryByRole('region', { name: 'done' })).toBeNull()

  fireEvent.click(screen.getByRole('checkbox'))
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(listReads(calls).slice(1).map((c) => c.path)).toEqual([
    open,
    '/api/tasks?status=done&order=newest&limit=30&batch=none',
    '/api/tasks?status=cancelled&order=newest&limit=30&batch=none',
  ])
  expect(batchReads(calls).slice(1).map((c) => c.path)).toEqual([
    '/api/batches?status=draft,queued,running,blocked,in_review',
    '/api/batches?status=done&order=newest&limit=30',
    '/api/batches?status=cancelled&order=newest&limit=30',
  ])
  expect(titles('done')).toEqual(['Task 2'])
  expect(titles('cancelled')).toEqual(['Task 3'])
  expect(within(group('done')).getByRole('button', { name: /Batch 8/ })).toBeInTheDocument()
  expect(within(group('cancelled')).getByRole('button', { name: /Batch 9/ })).toBeInTheDocument()
})

test('a ticked address asks for finished tasks from the start', async () => {
  const calls = serve({ tasks: [] })
  await show('/board?finished=1')
  expect(listReads(calls)).toHaveLength(3)
  expect(screen.getByRole('checkbox')).toBeChecked()
})

test('the project filter asks with the project', async () => {
  const calls = serve({ tasks: [row(1, 'running'), row(2, 'running', { project: 'api' })] })
  await show()
  fireEvent.change(screen.getByRole('combobox', { name: 'Project' }), { target: { value: 'api' } })
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(listReads(calls).map((c) => c.path)).toEqual([open, open + '&project=api'])
  expect(titles('running')).toEqual(['Task 2'])
})

test('each task links to its requested human action and a task working on its own has none', async () => {
  serve({ tasks: [
    row(1, 'blocked', { needs_you: true, needs: 'answer' }),
    row(2, 'blocked', { needs_you: true, needs: 'retry', stop_reason: 'ci_failed' }),
    row(3, 'in_review', { needs_you: true, needs: 'review' }),
    row(4, 'in_review', { needs_you: true, needs: 'take' }),
    row(5, 'running'),
  ] })
  await show()
  for (const [name, id] of [[/answer/i, 1], [/retry.*CI/i, 2], [/review/i, 3], [/take/i, 4]] as const) {
    expect(screen.getByRole('link', { name })).toHaveAttribute('href', '/tasks/' + id)
  }
  expect(within(group('running')).getByRole('link')).not.toHaveAccessibleName(/answer|retry|review|take/i)
})

test('an event moves a task to its new group without a reload', async () => {
  const world = { tasks: [row(1, 'queued')] }
  const calls = serve(world)
  await show()
  expect(titles('queued')).toEqual(['Task 1'])
  world.tasks = [row(1, 'running')]
  act(() => FakeEventSource.all[0].send(1, { task_id: 1 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  expect(screen.queryByRole('region', { name: 'queued' })).toBeNull()
  expect(titles('running')).toEqual(['Task 1'])
  expect(listReads(calls)).toHaveLength(2)
})

test('a status can be collapsed and a search reveals matching tasks', async () => {
  const calls = serve({ tasks: [row(1, 'running'), row(12, 'running', { title: 'Fix the parser for #123' })] })
  await show()
  expect(screen.queryAllByRole('region')).toEqual([group('running')])
  fireEvent.click(within(group('running')).getByRole('button'))
  expect(within(group('running')).queryAllByRole('link')).toHaveLength(0)
  fireEvent.click(within(group('running')).getByRole('button', { expanded: false }))
  expect(within(group('running')).getAllByRole('link')).toHaveLength(2)
  fireEvent.click(within(group('running')).getByRole('button'))

  const search = screen.getByRole('searchbox')
  for (const value of [' PARSER ', '#12', '12']) {
    fireEvent.change(search, { target: { value } })
    expect(within(group('running')).getByRole('link')).toHaveAttribute('href', '/tasks/12')
  }
  fireEvent.change(search, { target: { value: '#1' } })
  expect(within(group('running')).getByRole('link')).toHaveAttribute('href', '/tasks/1')
  fireEvent.change(search, { target: { value: '#2' } })
  expect(screen.queryAllByRole('region')).toHaveLength(0)
  fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }))
  expect(within(group('running')).getAllByRole('link')).toHaveLength(2)
  expect(listReads(calls).map((c) => c.path)).toEqual([open])
})

test('a wait is shown with the time it lasts until', async () => {
  const until = '2030-01-02T14:05:00Z'
  serve({ tasks: [row(1, 'blocked', { waiting: 'the wait as served', waiting_until: until })] })
  await show()
  const item = within(group('blocked')).getByRole('link')
  expect(item).toHaveTextContent('the wait as served')
  expect(item).toHaveTextContent(clock(until))
})

test('a full finished group says it shows the newest', async () => {
  const done = Array.from({ length: 30 }, (_, i) => row(i + 1, 'done'))
  serve({ tasks: [...done, row(31, 'cancelled'), row(32, 'cancelled')] })
  await show('/board?finished=1')
  expect(within(group('done')).getByRole('heading')).toHaveTextContent('newest 30')
  expect(within(group('cancelled')).getByRole('heading')).not.toHaveTextContent('newest')
  expect(within(group('cancelled')).getByRole('heading')).toHaveTextContent('2')
})

test('a finished group whose batches reach the limit says it shows the newest too', async () => {
  const done = Array.from({ length: 30 }, (_, i) => batch(i + 100, 'done', [[i + 200, 'done']]))
  serve({ tasks: [row(1, 'done'), row(2, 'cancelled')], batches: [...done, batch(9, 'cancelled', [[91, 'verified']])] })
  await show('/board?finished=1')
  expect(within(group('done')).getByRole('heading')).toHaveTextContent('newest 31')
  expect(within(group('cancelled')).getByRole('heading')).not.toHaveTextContent('newest')
  expect(within(group('cancelled')).getByRole('heading')).toHaveTextContent('2')
})

test('typing an ID keeps every character before the next navigation commits', async () => {
  serve({ tasks: [row(1, 'running'), row(31, 'running')] })
  await show()
  const input = screen.getByRole<HTMLInputElement>('searchbox')
  input.focus()
  act(() => {
    for (const char of '#31') fireEvent.change(input, { target: { value: input.value + char } })
  })
  expect(input).toHaveValue('#31')
  expect(within(group('running')).getByRole('link')).toHaveAttribute('href', '/tasks/31')
})

test('overlapping reads show progress and a late older response cannot roll it back', async () => {
  const reads: ((response: Response) => void)[] = []
  fakeServer((c) => {
    if (c.path === open) return new Promise<Response>((resolve) => reads.push(resolve))
    if (c.path === '/api/projects') return json({ projects: [{ id: 1, name: 'web' }] })
    if (c.path === '/api/tasks?needs_you=true') return json({ tasks: [] })
    if (c.path.startsWith('/api/batches?')) return json({ batches: [] })
  })
  await show()
  const refresh = async () => {
    act(() => FakeEventSource.all[0].send(1, { task_id: 1 }))
    await act(() => vi.advanceTimersByTimeAsync(2000))
  }
  const finish = (index: number, id: number) => act(async () => {
    reads[index](json({ tasks: [row(id, 'running')] }))
  })
  await refresh()
  await finish(0, 1)
  expect(titles('running')).toEqual(['Task 1'])
  await refresh()
  await finish(2, 3)
  await finish(1, 2)
  expect(titles('running')).toEqual(['Task 3'])
})

test('a saved filter for a removed project can be cleared', async () => {
  fakeServer((c) => {
    if (c.path === '/api/projects') return json({ projects: [{ id: 1, name: 'web' }] })
    if (c.path.endsWith('&project=removed')) return json({ error: 'removed' }, 400)
    if (c.path === open) return json({ tasks: [row(7, 'running')] })
    if (c.path === '/api/tasks?needs_you=true') return json({ tasks: [] })
    if (c.path.startsWith('/api/batches?')) return json({ batches: [] })
  })
  await show('/board?project=removed')
  const project = screen.getByRole('combobox', { name: 'Project' })
  expect(project).toHaveValue('removed')
  fireEvent.click(screen.getByRole('button', { name: 'Clear filters' }))
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(project).toHaveValue('')
  expect(titles('running')).toEqual(['Task 7'])
})

test('search keeps a capped history visible even when every finished task is filtered out', async () => {
  serve({ tasks: Array.from({ length: 30 }, (_, i) => row(i + 10, 'cancelled')) })
  await show('/board?finished=1&q=%231')
  expect(screen.queryAllByRole('region')).toHaveLength(0)
  expect(screen.getByRole('note')).toHaveTextContent('30')
  fireEvent.click(screen.getByRole('checkbox'))
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(screen.queryByRole('note')).toBeNull()
})

test('search, project and finished edits compose before navigation commits', async () => {
  serve({ tasks: [row(1, 'running'), row(55, 'done'), row(155, 'running', { project: 'api' })] })
  await show('/board?q=%231')
  const input = screen.getByRole<HTMLInputElement>('searchbox')
  const project = screen.getByRole('combobox', { name: 'Project' })
  act(() => {
    fireEvent.change(input, { target: { value: '55' } })
    fireEvent.change(project, { target: { value: 'web' } })
    fireEvent.click(screen.getByRole('checkbox'))
  })
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(input).toHaveValue('55')
  expect(project).toHaveValue('web')
  expect(screen.getByRole('checkbox')).toBeChecked()
  expect(screen.getAllByRole('region')).toEqual([group('done')])
  expect(titles('done')).toEqual(['Task 55'])
})

const names = (name: string) => within(group(name)).queryAllByText(/^Batch \d+$/).map((el) => el.textContent)
const batchRow = (name: string) => screen.getByText(name).closest('.board-row')!
const counts = () => within(screen.getByRole('main')).getByRole('status').textContent!.match(/\d+/g)

test('a batch is one row in the list of its status, and its tasks are in no list of their own', async () => {
  serve({
    tasks: [row(1, 'running'), row(2, 'blocked')],
    batches: [
      batch(5, 'running', [[51, 'verified'], [52, 'running'], [53, 'waiting']], { waiting: 'the wait as served' }),
      batch(6, 'blocked', [[61, 'verified'], [62, 'blocked']]),
      batch(7, 'draft', [[71, 'draft'], [72, 'draft']]),
    ],
  })
  await show()
  expect(screen.getAllByRole('region').map((el) => el.getAttribute('aria-label'))).toEqual(['running', 'blocked', 'draft'])
  expect(names('running')).toEqual(['Batch 5'])
  expect(names('blocked')).toEqual(['Batch 6'])
  expect(names('draft')).toEqual(['Batch 7'])
  expect(titles('running')).toEqual(['Task 1'])
  expect(titles('blocked')).toEqual(['Task 2'])
  expect(taskLinks('draft')).toHaveLength(0)
  expect(within(group('running')).getByRole('heading')).toHaveTextContent('2')
  expect(batchRow('Batch 5')).toHaveTextContent('1 of 3')
  expect(batchRow('Batch 5')).toHaveTextContent('the wait as served')
  expect([...batchRow('Batch 5').querySelectorAll('.marks i')].map((i) => i.className)).toEqual(['verified', 'running', 'waiting'])
  expect(batchRow('Batch 7')).toHaveTextContent('2 tasks')
})

test('a batch opens to its tasks in order, each a link to its page, and closes again', async () => {
  const b = batch(5, 'running', [[53, 'verified'], [51, 'running'], [52, 'waiting']])
  b.tasks[2].waiting = 'the wait as served'
  const calls = serve({ tasks: [], batches: [b] })
  await show()
  const opener = within(group('running')).getByRole('button', { name: /Batch 5/ })
  expect(opener).toHaveAttribute('aria-expanded', 'false')
  expect(taskLinks('running')).toHaveLength(0)
  expect(batchReads(calls).map((c) => c.path)).not.toContain('/api/batches/5')

  fireEvent.click(opener)
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(opener).toHaveAttribute('aria-expanded', 'true')
  const links = taskLinks('running')
  expect(links.map((l) => l.getAttribute('href'))).toEqual(['/tasks/53', '/tasks/51', '/tasks/52'])
  expect(links.map((l) => l.getAttribute('aria-current'))).toEqual([null, 'step', null])
  expect(links[0]).toHaveTextContent(duration(60000))
  expect(links[2]).toHaveTextContent('the wait as served')

  fireEvent.click(opener)
  expect(opener).toHaveAttribute('aria-expanded', 'false')
  expect(taskLinks('running')).toHaveLength(0)
})

test('the head counts tasks and batches, and the search and the project filter batches as they filter tasks', async () => {
  const calls = serve({
    tasks: [row(1, 'running'), row(2, 'draft', { project: 'api' }), row(3, 'blocked', { title: 'Fix the parser' })],
    batches: [batch(5, 'running', [[51, 'running']], { name: 'Follow-up to #1' }), batch(6, 'draft', [[61, 'draft']], { project: 'api', name: 'Parser rewrite' })],
  })
  await show()
  expect(counts()).toEqual(['3', '2', '2'])

  const search = screen.getByRole('searchbox')
  fireEvent.change(search, { target: { value: ' PARSER ' } })
  expect(screen.queryByText('Follow-up to #1')).toBeNull()
  expect(within(group('draft')).getByText('Parser rewrite')).toBeInTheDocument()
  expect(within(group('blocked')).getByRole('link')).toHaveAttribute('href', '/tasks/3')
  expect(counts()).toEqual(['2', '2'])
  fireEvent.change(search, { target: { value: '#1' } })
  expect(screen.queryByText('Parser rewrite')).toBeNull()
  expect(screen.queryByText('Follow-up to #1')).toBeNull()
  expect(counts()).toEqual(['1', '1'])
  // A task's number finds the batch that holds it; a batch's own number is no task's.
  fireEvent.change(search, { target: { value: '#61' } })
  expect(within(group('draft')).getByText('Parser rewrite')).toBeInTheDocument()
  expect(screen.queryByText('Follow-up to #1')).toBeNull()
  expect(counts()).toEqual(['1', '1'])
  fireEvent.change(search, { target: { value: '51' } })
  expect(within(group('running')).getByText('Follow-up to #1')).toBeInTheDocument()
  expect(screen.queryByText('Parser rewrite')).toBeNull()
  fireEvent.change(search, { target: { value: '#6' } })
  expect(screen.queryAllByRole('region')).toHaveLength(0)
  fireEvent.change(search, { target: { value: '' } })

  fireEvent.change(screen.getByRole('combobox', { name: 'Project' }), { target: { value: 'api' } })
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(batchReads(calls).map((c) => c.path).at(-1)).toBe('/api/batches?status=draft,queued,running,blocked,in_review&project=api')
  expect(screen.queryByText('Follow-up to #1')).toBeNull()
  expect(within(group('draft')).getByText('Parser rewrite')).toBeInTheDocument()
  expect(counts()).toEqual(['1', '1'])
})

test("a batch that needs a person says which of its tasks, and what to do as a task's row says it", async () => {
  serve({
    tasks: [row(1, 'blocked', { needs_you: true, needs: 'retry', stop_reason: 'verify_failed' }), row(2, 'in_review', { needs_you: true, needs: 'review' })],
    batches: [
      batch(6, 'blocked', [[61, 'verified'], [62, 'blocked'], [63, 'waiting']], {
        needs_you: true, needs: 'retry', needs_task: 62, needs_position: 2, stop_reason: 'verify_failed',
      }),
      batch(7, 'in_review', [[71, 'verified'], [72, 'verified']], { needs_you: true, needs: 'review', needs_task: 72, needs_position: 2 }),
      batch(5, 'running', [[51, 'running']]),
    ],
  })
  await show()
  const action = (el: Element) => el.querySelector('.row-action')?.textContent ?? ''
  const stop = action(screen.getByRole('link', { name: /Task 1/ }))
  const line = action(batchRow('Batch 6'))
  expect(line.toLowerCase().endsWith(stop.toLowerCase())).toBe(true)
  expect(line.slice(0, -stop.length)).toMatch(/\b2\b/)
  expect(action(batchRow('Batch 7'))).toBe(action(screen.getByRole('link', { name: /Task 2/ })))
  expect(action(batchRow('Batch 5'))).toBe('')
})

test('an event refetches the batches and the tasks of an opened row', async () => {
  const world = { tasks: [], batches: [batch(5, 'running', [[51, 'verified'], [52, 'running']])] }
  const calls = serve(world)
  await show()
  fireEvent.click(screen.getByRole('button', { name: /Batch 5/ }))
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(taskLinks('running')).toHaveLength(2)

  world.batches = [batch(5, 'blocked', [[51, 'verified'], [52, 'blocked']])]
  act(() => FakeEventSource.all[0].send(1, { task_id: 52 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  expect(screen.queryByRole('region', { name: 'running' })).toBeNull()
  expect(within(group('blocked')).getByRole('button', { name: /Batch 5/ })).toHaveAttribute('aria-expanded', 'true')
  expect(within(group('blocked')).getByRole('link', { name: /Task 52/ })).toHaveTextContent('blocked')
  expect(batchReads(calls).filter((c) => c.path === '/api/batches/5')).toHaveLength(2)
})

test('a late older read of an opened row cannot roll it back', async () => {
  const reads: ((response: Response) => void)[] = []
  fakeServer((c) => {
    if (c.path === '/api/batches/5') return new Promise<Response>((resolve) => reads.push(resolve))
    if (c.path.startsWith('/api/batches?')) return json({ batches: [batch(5, 'running', [[51, 'running']])] })
    if (c.path === '/api/projects') return json({ projects: [{ id: 1, name: 'web' }] })
    if (c.path.startsWith('/api/tasks?')) return json({ tasks: [] })
  })
  await show()
  fireEvent.click(screen.getByRole('button', { name: /Batch 5/ }))
  act(() => FakeEventSource.all[0].send(1, { task_id: 51 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  expect(reads).toHaveLength(2)
  await act(async () => reads[1](json(batch(5, 'blocked', [[51, 'blocked']]))))
  await act(async () => reads[0](json(batch(5, 'running', [[51, 'running']]))))
  expect(screen.getByRole('link', { name: /Task 51/ })).toHaveTextContent('blocked')
})

test('an opened row keeps its tasks when a read of them fails, and a batch gone from the lists is read no more', async () => {
  const world: { tasks: Row[]; batches: Batch[]; down?: boolean } = {
    tasks: [], batches: [batch(5, 'running', [[51, 'running']]), batch(6, 'running', [[61, 'running']])],
  }
  const calls = serve(world)
  await show()
  fireEvent.click(screen.getByRole('button', { name: /Batch 5/ }))
  fireEvent.click(screen.getByRole('button', { name: /Batch 6/ }))
  await act(() => vi.advanceTimersByTimeAsync(0))
  const event = async () => {
    act(() => FakeEventSource.all[0].send(1, { task_id: 51 }))
    await act(() => vi.advanceTimersByTimeAsync(2000))
  }

  world.down = true
  world.batches = [world.batches[0]]
  await event()
  expect(within(group('running')).getByRole('link', { name: /Task 51/ })).toBeInTheDocument()
  expect(within(group('running')).getByText('the server is restarting')).toBeInTheDocument()

  world.down = false
  await event()
  expect(within(group('running')).queryByText('the server is restarting')).toBeNull()
  expect(batchReads(calls).filter((c) => c.path === '/api/batches/6')).toHaveLength(2)
  expect(batchReads(calls).filter((c) => c.path === '/api/batches/5')).toHaveLength(3)
})

test("a batch's name links to its page above the row's opener", async () => {
  serve({ tasks: [], batches: [batch(5, 'running', [[51, 'running']])] })
  await show()
  const name = within(group('running')).getByRole('link', { name: 'Batch 5' })
  expect(name).toHaveAttribute('href', '/batches/5')
  expect(name.closest('.batch-row')).toContainElement(within(group('running')).getByRole('button', { name: /Batch 5/ }))
})

test('New batch opens its dialog with the project the board shows, and hands a project with no free draft to New task', async () => {
  const calls = serve({ tasks: [row(1, 'draft', { project: 'web' })] })
  await show('/board?project=api')
  fireEvent.click(screen.getByRole('button', { name: 'New batch' }))
  await act(() => vi.advanceTimersByTimeAsync(0))
  const dialog = screen.getByRole('dialog', { name: 'New batch' })
  expect(within(dialog).getByRole('combobox', { name: 'Project' })).toHaveValue('api')
  expect(calls.map((c) => c.path)).toContain('/api/tasks?status=draft&batch=none&project=api')
  expect(within(dialog).queryByRole('button', { name: 'Create' })).toBeNull()

  fireEvent.click(within(dialog).getByRole('button', { name: 'New task' }))
  expect(screen.queryByRole('dialog', { name: 'New batch' })).toBeNull()
  expect(screen.getByRole('dialog', { name: 'New task' })).toBeInTheDocument()
})

test("a cancelled batch's opened row raises none of its tasks", async () => {
  serve({ tasks: [], batches: [batch(7, 'cancelled', [[71, 'verified'], [72, 'cancelled']])] })
  await show('/board?finished=1')
  fireEvent.click(within(group('cancelled')).getByRole('button', { name: /Batch 7/ }))
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(taskLinks('cancelled').map((l) => l.getAttribute('aria-current'))).toEqual([null, null])
})

// Add to batch: task 7, a free draft of web, beside batch 3, a draft of web, and batch 4 of api.
function viewOf(r: Row, more: Partial<Task> = {}): Task {
  return {
    id: r.id, project: r.project, title: r.title, body: '', requester: 'api', created_at: r.created_at, status: r.status, needs_you: false, needs: '',
    needs_you_since: null, waiting: '', waiting_until: null, dependencies: [], stop: null, questions: [], review: null, pull_request: null, change: null,
    turns: 0, duration_ms: 0, cost_estimate_usd: 0, cost_missing_sessions: 0, usage: [], budget: { turns: 0, max_turns: 1, minutes: 0, max_minutes: 1 },
    images: [], batch: null, issue: null, ...more,
  }
}

function shelf(more: Partial<Task> = {}): World {
  const world: World = {
    tasks: [row(7, 'draft'), row(8, 'running')],
    batches: [batch(3, 'draft', [[5, 'draft'], [6, 'draft']]), batch(4, 'draft', [[41, 'draft']], { project: 'api' })],
  }
  world.views = { 7: viewOf(world.tasks[0], more) }
  // A write appends as the server does, at the next version: the task leaves the plain list for the batch's.
  world.write = (c) => {
    const sent = c.body as { version: number; tasks: number[] }
    const b = world.batches!.find((x) => c.path === `/api/batches/${x.id}`)!
    if (sent.version !== b.version) return json({ error: 'the batch has changed since it was read' }, 409)
    const next = { ...batch(b.id, 'draft', sent.tasks.map((t) => [t, 'draft'])), version: b.version + 1 }
    world.batches = world.batches!.map((x) => (x.id === b.id ? next : x))
    world.tasks = world.tasks.filter((t) => !sent.tasks.includes(t.id))
    return json(next)
  }
  return world
}

const addButton = (id: number) => screen.queryByRole('button', { name: `Add to batch: task ${id}` })
const chooser = () => within(screen.getByRole('dialog'))
const writes = (calls: Call[]) => calls.filter((c) => c.method !== 'GET').map((c) => [c.method, c.path, c.body])

test("only a draft's row offers Add to batch, which appends the task to a draft batch of its project and opens the batch with it last", async () => {
  const calls = serve(shelf())
  await show()
  expect(addButton(8)).toBeNull()
  expect(within(group('draft')).getByRole('link', { name: 'Task 7' })).toHaveAttribute('href', '/tasks/7')

  fireEvent.click(addButton(7)!)
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(calls.some((c) => c.path === '/api/batches?status=draft&project=web')).toBe(true)
  expect(chooser().getAllByRole('radio').map((r) => r.closest('label')!.querySelector('.pk-t')!.textContent)).toEqual(['Batch 3'])
  fireEvent.click(chooser().getByRole('radio', { name: /Batch 3/ }))
  fireEvent.click(chooser().getByRole('button', { name: 'Add' }))
  await act(() => vi.advanceTimersByTimeAsync(0))

  expect(writes(calls)).toEqual([['PATCH', '/api/batches/3', { version: 1, tasks: [5, 6, 7] }]])
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(screen.getByText(/Task 7 joined Batch 3/)).toHaveTextContent(/3\D+3/)
  expect(within(screen.getByText(/Task 7 joined Batch 3/)).getByRole('link')).toHaveAttribute('href', '/batches/3')
  expect(screen.getByRole('button', { name: 'Tasks of Batch 3' })).toHaveAttribute('aria-expanded', 'true')
  expect(within(document.getElementById('batch-3')!).getAllByRole('link').map((a) => a.getAttribute('href'))).toEqual(['/tasks/5', '/tasks/6', '/tasks/7'])
  expect(addButton(7)).toBeNull()
})

test('a draft whose row depends on another task offers no Add to batch, as its page offers none, while a free draft does', async () => {
  const world = shelf({ dependencies: [{ id: 8, status: 'running' }] })
  world.tasks = [row(7, 'draft', { depends_on: [8] }), row(8, 'running'), row(9, 'draft')]
  const calls = serve(world)
  await show()
  expect(within(group('draft')).getByRole('link', { name: /Task 7/ })).toHaveAttribute('href', '/tasks/7')
  expect(addButton(7)).toBeNull()
  expect(addButton(9)).not.toBeNull()
  expect(calls.filter((c) => c.path.startsWith('/api/batches?status=draft&'))).toHaveLength(0)
})

test("dismissing the board's chooser sends nothing and leaves the draft's row", async () => {
  const calls = serve(shelf())
  await show()
  fireEvent.click(addButton(7)!)
  await act(() => vi.advanceTimersByTimeAsync(0))
  fireEvent.click(chooser().getByRole('radio', { name: /Batch 3/ }))
  fireEvent.keyDown(document, { key: 'Escape' })
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(writes(calls)).toHaveLength(0)
  expect(addButton(7)).not.toBeNull()
})

test("a project with no draft batch offers New batch, which opens with the project and the task ticked", async () => {
  const world = shelf()
  world.batches = world.batches!.filter((b) => b.project !== 'web')
  serve(world)
  await show()
  fireEvent.click(addButton(7)!)
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(chooser().getByText('web has no draft batch that can take it')).toBeInTheDocument()
  fireEvent.click(chooser().getByRole('button', { name: 'New batch' }))
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(screen.getByRole('dialog', { name: 'New batch' })).toBeInTheDocument()
  expect(within(screen.getByRole('dialog', { name: 'New batch' })).getByRole('combobox', { name: 'Project' })).toHaveValue('web')
  expect(screen.getByRole('checkbox', { name: /#7/ })).toBeChecked()
})

test("an imported issue's row carries GitHub's mark, and one held for its screen offers no Add to batch", async () => {
  const issue = (number: number, screen: NonNullable<Row['issue']>['screen']): Row['issue'] => ({
    number, url: `https://github.com/acme/web/issues/${number}`, screen, screening: false, trigger: '', failures: 0, failure: '',
  })
  serve({ tasks: [row(7, 'draft', { issue: issue(212, 'flagged') }), row(8, 'draft', { issue: issue(214, 'passed') }), row(9, 'draft')] })
  await show()
  expect(within(group('draft')).getByRole('img', { name: 'From GitHub issue 212' })).toBeInTheDocument()
  expect(within(group('draft')).getByRole('img', { name: 'From GitHub issue 214' })).toBeInTheDocument()
  expect(within(group('draft')).getAllByRole('img', { name: /^From GitHub issue/ })).toHaveLength(2)
  expect(addButton(7)).toBeNull()
  expect(addButton(8)).not.toBeNull()
})
