import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router'
import App from '../../App.tsx'
import type { Batch, BatchMark, Row, Task } from '../../api/types.ts'
import { FakeEventSource, fakeServer, json, narrow, type Call } from '../../test-server.ts'

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

const none = { edit: false, rename: false, start: false, skip: false, finish: false, cancel: false, delete: false }
type Can = Partial<Batch['can']>

function row(id: number, more: Partial<Row> = {}): Row {
  return {
    id, project: 'web', title: `Task ${id}`, status: 'draft', needs_you: false, needs: '', needs_you_since: null, stop_reason: '', waiting: '',
    waiting_until: null, pull_request_ready: false, created_at: '2030-01-02T03:00:00Z', batch: null, excerpt: '', image_count: 0, depends_on: [], issue: null, ...more,
  }
}

// Batch 2 of the tasks with the ids and marks, in order, with what can allows.
function view(status: Batch['status'], tasks: [number, BatchMark][], can: Can = {}, more: Partial<Batch> = {}): Batch {
  const verified = tasks.filter(([, m]) => m === 'verified' || m === 'done').length
  return {
    id: 2, project: 'web', name: 'Image attachments', status, version: 4, size: tasks.length, verified, marks: tasks.map(([, m]) => m),
    needs_you: false, needs: '', needs_you_since: null, needs_task: null, needs_position: null, stop_reason: '', task_ids: tasks.map(([id]) => id),
    waiting: '', pull_request_ready: false, created_at: '2030-01-02T03:00:00Z', started_at: status === 'draft' ? null : '2030-01-02T04:00:00Z',
    tasks: tasks.map(([id, mark], i) => ({
      ...row(id, { status: mark === 'verified' ? 'in_review' : mark === 'waiting' ? 'draft' : mark, batch: { id: 2, name: 'Image attachments', position: i + 1, size: tasks.length } }),
      mark, duration_ms: mark === 'waiting' || mark === 'draft' ? 0 : 60000,
    })),
    complete: false, pull_request: null, branch: 'cavu/image-attachments', can: { ...none, ...can }, duration_ms: 0, cost_estimate_usd: 0, cost_missing_sessions: 0,
    ...more,
  }
}

const pr = (more: Partial<NonNullable<Batch['pull_request']>> = {}) => ({
  number: 84, url: 'https://github.com/acme/web/pull/84', branch: 'cavu/image-attachments', head: '8d3e0c51a2f4', state: 'open' as const,
  checks: '' as const, failed_checks: [], ready: false, ...more,
})

function taskView(id: number, more: Partial<Task>): Task {
  return {
    id, project: 'web', title: `Task ${id}`, body: '', requester: 'api', created_at: '2030-01-02T03:00:00Z', status: 'blocked', needs_you: true, needs: 'retry',
    needs_you_since: '2030-01-02T05:00:00Z', waiting: '', waiting_until: null, dependencies: [], stop: null, questions: [], review: null, pull_request: null,
    change: null, turns: 0, duration_ms: 0, cost_estimate_usd: 0, cost_missing_sessions: 0, usage: [], budget: { turns: 0, max_turns: 1, minutes: 0, max_minutes: 1 },
    images: [], batch: null, issue: null, ...more,
  }
}

const running = (can: Can = { edit: true, finish: true, cancel: true }) =>
  view('running', [[51, 'verified'], [52, 'verified'], [53, 'running'], [54, 'waiting'], [55, 'waiting'], [56, 'waiting']], can, { pull_request: pr() })

const failed = () =>
  view('blocked', [[51, 'verified'], [52, 'verified'], [53, 'blocked'], [54, 'waiting'], [55, 'waiting']], { edit: true, skip: true, finish: true, cancel: true }, {
    needs_you: true, needs: 'retry', needs_task: 53, needs_position: 3, stop_reason: 'verify_failed', pull_request: pr(),
  })
const failedTask = () =>
  taskView(53, { stop: { reason: 'verify_failed', explanation: 'The change did not pass the verify command.', action: 'retry', resets_at: null } })

type World = {
  batch: Batch
  tasks?: Record<number, Task>
  drafts?: Row[]
  // What the batch's write answers, when not the batch as the write makes it.
  write?: (c: Call) => Response | undefined
  // The batch a read after a write sees, when another hand changed it.
  next?: Batch
}

const isWrite = (c: Call) => c.method !== 'GET' && c.path.startsWith('/api/batches/')
const writes = (calls: Call[]) => calls.filter(isWrite).map((c) => [c.method, c.path, c.body])
const batchReads = (calls: Call[]) => calls.filter((c) => c.method === 'GET' && c.path === '/api/batches/2')

// A PATCH takes the tasks in the order sent at the next version; an action answers the batch as it is.
function serve(world: World) {
  return fakeServer((c) => {
    if (c.path === '/api/projects') return json({ projects: [{ id: 1, name: 'web' }] })
    if (c.path.startsWith('/api/tasks?status=draft&batch=none')) return json({ tasks: world.drafts ?? [] })
    if (c.path.startsWith('/api/tasks?')) return json({ tasks: [] })
    if (c.path.startsWith('/api/batches?')) return json({ batches: [] })
    if (isWrite(c)) {
      const answer = world.write?.(c)
      if (answer) return answer
      if (c.body && typeof c.body === 'object' && 'action' in c.body && c.body.action === 'delete') return new Response(null, { status: 204 })
      const sent = c.body as { name?: string; tasks?: number[] }
      const b = world.batch
      const tasks = (sent.tasks ?? b.task_ids).map((id) => b.tasks.find((t) => t.id === id) ?? { ...row(id), mark: 'draft' as const, duration_ms: 0 })
      world.batch = { ...b, version: b.version + 1, name: sent.name ?? b.name, tasks, task_ids: tasks.map((t) => t.id), size: tasks.length }
      return json(world.batch)
    }
    if (c.path === '/api/batches/2') {
      if (world.next) world.batch = world.next
      return json(world.batch)
    }
    const task = /^\/api\/tasks\/(\d+)(\/actions)?$/.exec(c.path)
    if (task && world.tasks?.[Number(task[1])]) return json(world.tasks[Number(task[1])])
  })
}

async function show(world: World, phone = false) {
  vi.useFakeTimers()
  narrow(phone)
  const calls = serve(world)
  render(
    <MemoryRouter initialEntries={['/batches/2']}>
      <Routes>
        <Route path="/board" element={<p>the board</p>} />
        <Route path="*" element={<App />} />
      </Routes>
    </MemoryRouter>,
  )
  await act(() => vi.advanceTimersByTimeAsync(0))
  return calls
}

const settle = () => act(() => vi.advanceTimersByTimeAsync(0))
const button = (name: string | RegExp) => screen.queryByRole('button', { name })
const head = () => document.querySelector<HTMLElement>('.page-head')!
const page = () => within(document.querySelector<HTMLElement>('.batch-page')!)
const box = () => document.querySelector<HTMLElement>('.needs')
const list = () => screen.getByRole('list', { name: 'Tasks' })
const rowOf = (id: number) => within(list()).getByRole('link', { name: `Task ${id}` }).closest('li')!
const order = () => within(list()).getAllByRole('link').filter((l) => /^Task \d+$/.test(l.textContent!)).map((l) => Number(l.textContent!.slice(5)))
const grip = (id: number) => within(rowOf(id)).queryByRole('button', { name: /move/i })
const takeOut = (id: number) => within(rowOf(id)).queryByRole('button', { name: /take/i })
const locked = (id: number) => within(rowOf(id)).queryByRole('img')

test('a draft batch offers Start, Delete and a new name, and each of its tasks can be moved, edited and taken out', async () => {
  await show({ batch: view('draft', [[51, 'draft'], [52, 'draft'], [53, 'draft']], { edit: true, rename: true, start: true, delete: true }) })
  expect(screen.getByRole('heading', { level: 1, name: 'Image attachments' })).toBeInTheDocument()
  expect(within(document.querySelector<HTMLElement>('.crumb')!).getByRole('link', { name: 'Board' })).toHaveAttribute('href', '/board')
  for (const name of ['Start', 'Delete batch', 'Rename']) expect(within(head()).getByRole('button', { name })).toBeInTheDocument()
  for (const name of [/cancel/i, /finish/i, /skip/i]) expect(button(name)).toBeNull()
  expect(box()).toBeNull()
  expect(order()).toEqual([51, 52, 53])
  for (const id of [51, 52, 53]) {
    expect(grip(id)).toBeInTheDocument()
    expect(takeOut(id)).toBeInTheDocument()
    expect(within(rowOf(id)).getByRole('link', { name: /edit/i })).toHaveAttribute('href', `/tasks/${id}?edit=1`)
    expect(within(rowOf(id)).getByRole('link', { name: `Task ${id}` })).toHaveAttribute('href', `/tasks/${id}`)
    expect(locked(id)).toBeNull()
  }
  expect(button('Add a task')).toBeInTheDocument()
})

test('what can forbids is not offered', async () => {
  await show({ batch: view('draft', [[51, 'draft'], [52, 'draft']]) })
  for (const name of [/start/i, /delete/i, /rename/i, /cancel/i, /finish/i, /skip/i, /add a task/i, /move/i, /take/i]) expect(button(name)).toBeNull()
  expect(within(list()).queryAllByRole('link', { name: /edit/i })).toHaveLength(0)
  expect(locked(51)).toBeInTheDocument()
})

test('Start and a new name are each one write with the version read, and the page shows the batch it answers', async () => {
  const world: World = { batch: view('draft', [[51, 'draft']], { edit: true, rename: true, start: true, delete: true }) }
  world.write = (c) => ((c.body as { action?: string }).action === 'start' ? json(view('running', [[51, 'running']], { cancel: true }, { version: 9 })) : undefined)
  const calls = await show(world)
  fireEvent.click(button('Rename')!)
  const name = screen.getByRole('textbox', { name: 'Name' })
  expect(name).toHaveFocus()
  fireEvent.keyDown(name, { key: 'Escape' })
  expect(screen.queryByRole('textbox', { name: 'Name' })).toBeNull()
  fireEvent.click(button('Rename')!)
  fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), { target: { value: '  ' } })
  expect(button('Save')).toBeDisabled()
  fireEvent.change(screen.getByRole('textbox', { name: 'Name' }), { target: { value: 'Attachments' } })
  fireEvent.click(button('Save')!)
  await settle()
  expect(screen.getByRole('heading', { level: 1, name: 'Attachments' })).toBeInTheDocument()
  fireEvent.click(button('Start')!)
  await settle()
  expect(writes(calls)).toEqual([
    ['PATCH', '/api/batches/2', { version: 4, name: 'Attachments' }],
    ['POST', '/api/batches/2/actions', { action: 'start', version: 5 }],
  ])
  expect(button('Start')).toBeNull()
  expect(within(head()).getByRole('button', { name: /cancel/i })).toBeInTheDocument()
})

test('Delete asks first, and a delete goes to the board', async () => {
  const calls = await show({ batch: view('draft', [[51, 'draft'], [52, 'draft']], { delete: true }) })
  fireEvent.click(button('Delete batch')!)
  const ask = screen.getByRole('dialog')
  fireEvent.click(within(ask).getByRole('button', { name: /keep/i }))
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(writes(calls)).toEqual([])
  fireEvent.click(button('Delete batch')!)
  fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: /delete/i }))
  await settle()
  expect(writes(calls)).toEqual([['POST', '/api/batches/2/actions', { action: 'delete', version: 4 }]])
  expect(screen.getByText('the board')).toBeInTheDocument()
})

test('a running batch offers Finish here and Cancel in its head, raises its current task and locks the tasks that started', async () => {
  await show({ batch: running() })
  expect(within(head()).getByRole('button', { name: /finish here/i })).toBeInTheDocument()
  expect(within(head()).getByRole('button', { name: /cancel/i })).toBeInTheDocument()
  for (const name of [/start/i, /delete/i, /rename/i, /skip/i]) expect(button(name)).toBeNull()
  expect(box()).toBeNull()
  expect(rowOf(53)).toHaveAttribute('aria-current', 'step')
  expect(rowOf(54)).not.toHaveAttribute('aria-current')
  for (const id of [51, 52, 53]) {
    expect(locked(id)).toBeInTheDocument()
    expect(grip(id)).toBeNull()
    expect(takeOut(id)).toBeNull()
  }
  for (const id of [54, 55, 56]) expect(grip(id)).toBeInTheDocument()
  expect(button('Add a task')).toBeInTheDocument()
  expect(within(document.querySelector('.task-meta')!).getByRole('link', { name: '84' })).toHaveAttribute('href', 'https://github.com/acme/web/pull/84')
})

test("a batch stopped on a failure shows that task's box with its Retry and the batch's Skip, Finish here and Cancel, over what waits", async () => {
  const world: World = { batch: failed(), tasks: { 53: failedTask() } }
  const calls = await show(world)
  expect(calls.map((c) => c.path)).toContain('/api/tasks/53')
  const stop = box()!
  for (const name of ['Retry', /skip/i, /finish here/i, /cancel/i]) expect(within(stop).getByRole('button', { name })).toBeInTheDocument()
  expect(within(head()).queryAllByRole('button')).toHaveLength(0)
  expect(within(stop).getByRole('link', { name: 'Task 53' })).toHaveAttribute('href', '/tasks/53')
  const waits = stop.querySelector('.wait')!
  for (const fact of ['4', '5', '84', '1', '2']) expect(waits).toHaveTextContent(fact)

  world.tasks![53] = { ...failedTask(), status: 'running', needs_you: false, needs: '', stop: null }
  world.next = { ...failed(), status: 'running', needs_you: false, needs: '', needs_task: null, needs_position: null, stop_reason: '' }
  fireEvent.click(within(stop).getByRole('button', { name: 'Retry' }))
  await settle()
  expect(calls.filter((c) => c.method === 'POST').map((c) => [c.path, c.body])).toEqual([['/api/tasks/53/actions', { action: 'retry' }]])
  expect(box()).toBeNull()
  expect(within(head()).getByRole('button', { name: /finish here/i })).toBeInTheDocument()
})

test("a batch stopped on a question offers the task's answer and the batch's actions", async () => {
  const question = taskView(53, {
    needs: 'answer', questions: [{ question: 'Serve SVG too?', suggested_answer: 'Only PNG.' }],
    stop: { reason: 'question', explanation: 'Serve SVG too?', action: 'answer', resets_at: null },
  })
  const world: World = { batch: { ...failed(), needs: 'answer', stop_reason: 'question' }, tasks: { 53: question } }
  const calls = await show(world)
  const stop = box()!
  fireEvent.click(within(stop).getByRole('button', { name: 'Use its assumptions' }))
  expect(within(stop).getByRole('textbox', { name: 'Answer' })).toHaveValue('Only PNG.')
  for (const name of [/skip/i, /finish here/i, /cancel/i]) expect(within(stop).getByRole('button', { name })).toBeInTheDocument()
  fireEvent.click(within(stop).getByRole('button', { name: 'Answer' }))
  await settle()
  expect(calls.filter((c) => c.method === 'POST').map((c) => [c.path, c.body])).toEqual([['/api/tasks/53/actions', { action: 'answer', text: 'Only PNG.' }]])
})

test.each([
  ['skip', /skip/i],
  ['finish', /finish here/i],
  ['cancel', /cancel/i],
] as const)('%s asks first, and sends one action with the version read', async (action, name) => {
  const calls = await show({ batch: failed(), tasks: { 53: failedTask() } })
  fireEvent.click(within(box()!).getByRole('button', { name }))
  fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: /keep/i }))
  expect(screen.queryByRole('dialog')).toBeNull()
  fireEvent.click(within(box()!).getByRole('button', { name }))
  const ask = screen.getByRole('dialog')
  fireEvent.click(within(ask).getAllByRole('button').at(-1)!)
  await settle()
  expect(writes(calls)).toEqual([['POST', '/api/batches/2/actions', { action, version: 4 }]])
})

test("a complete batch's item is the watcher's review, with no Skip and no Finish here", async () => {
  const done = view('in_review', [[51, 'verified'], [52, 'verified']], { cancel: true }, {
    complete: true, needs_you: true, needs: 'review', needs_task: 52, needs_position: 2, pull_request: pr({ checks: 'passed', ready: true }),
  })
  // The watcher's own change touches a workflow; the box does not show it as the batch's.
  const change = { head_commit: 'abc', files_changed: 1, diff_stat: [], flagged: { workflows: ['.github/workflows/ci.yaml'], instructions: [], large: [] } }
  const watcher = taskView(52, { status: 'in_review', needs: 'review', pull_request: pr({ checks: 'passed', ready: true }), change })
  await show({ batch: done, tasks: { 52: watcher } })
  expect(box()!.querySelector('.flag')).toBeNull()
  expect(within(box()!).getByRole('link', { name: 'Open pull request' })).toHaveAttribute('href', 'https://github.com/acme/web/pull/84')
  for (const name of [/skip/i, /finish/i, /move/i, /take/i, /add a task/i]) expect(button(name)).toBeNull()
  expect(within(box()!).queryByRole('button', { name: /cancel/i })).toBeNull()
  expect(within(head()).getByRole('button', { name: /cancel/i })).toBeInTheDocument()
  expect(rowOf(52)).not.toHaveAttribute('aria-current')
})

test('a done batch offers nothing and locks every task', async () => {
  await show({ batch: view('done', [[51, 'done'], [52, 'done']], {}, { complete: true, pull_request: pr({ state: 'merged' }) }) })
  expect(within(head()).queryAllByRole('button')).toHaveLength(0)
  expect(box()).toBeNull()
  for (const id of [51, 52]) expect(locked(id)).toBeInTheDocument()
})

test('a 409 reads the batch again, shows it and says it changed meanwhile, and nothing is sent again', async () => {
  const world: World = { batch: view('draft', [[51, 'draft']], { start: true, delete: true }) }
  world.write = () => {
    world.next = view('draft', [[51, 'draft'], [52, 'draft']], { start: true, delete: true }, { version: 6 })
    return json({ error: 'the batch has changed' }, 409)
  }
  const calls = await show(world)
  fireEvent.click(button('Start')!)
  await settle()
  expect(order()).toEqual([51, 52])
  expect(page().getByRole('status')).toHaveTextContent(/./)
  expect(writes(calls)).toHaveLength(1)
  expect(batchReads(calls)).toHaveLength(2)

  world.write = () => json({ error: 'the refusal as served' }, 400)
  fireEvent.click(button('Start')!)
  await settle()
  expect(screen.getByRole('alert')).toHaveTextContent('the refusal as served')
  expect(writes(calls).at(-1)).toEqual(['POST', '/api/batches/2/actions', { action: 'start', version: 6 }])
})

test('from the keyboard a task is picked up, moved among the tasks that have not started and put down as one edit', async () => {
  const calls = await show({ batch: running() })
  const g = grip(55)!
  g.focus()
  fireEvent.click(g)
  fireEvent.keyDown(g, { key: 'ArrowUp' })
  fireEvent.keyDown(g, { key: 'ArrowUp' })
  fireEvent.keyDown(g, { key: 'ArrowUp' })
  expect(order()).toEqual([51, 52, 53, 55, 54, 56])
  fireEvent.keyDown(g, { key: 'Escape' })
  expect(order()).toEqual([51, 52, 53, 54, 55, 56])
  expect(writes(calls)).toEqual([])

  fireEvent.click(g)
  fireEvent.keyDown(g, { key: 'ArrowDown' })
  fireEvent.click(g)
  await settle()
  expect(writes(calls)).toEqual([['PATCH', '/api/batches/2', { version: 4, tasks: [51, 52, 53, 54, 56, 55] }]])
  expect(order()).toEqual([51, 52, 53, 54, 56, 55])
  expect(document.activeElement).toBe(grip(55))
})

test('with a pointer a task is dragged by its grip and dropped as one edit', async () => {
  const calls = await show({ batch: running() })
  // Each row is 40 pixels high, at its place in the list.
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
    const i = [...this.parentElement!.children].indexOf(this)
    return { top: i * 40, bottom: i * 40 + 40, height: 40, left: 0, right: 0, width: 0, x: 0, y: i * 40, toJSON: () => ({}) } as DOMRect
  })
  const g = grip(54)!
  fireEvent.pointerDown(g, { pointerId: 1, button: 0, clientY: 140 })
  fireEvent.pointerMove(g, { pointerId: 1, clientY: 235 })
  expect(order()).toEqual([51, 52, 53, 55, 56, 54])
  fireEvent.pointerMove(g, { pointerId: 1, clientY: 20 })
  expect(order()).toEqual([51, 52, 53, 54, 55, 56])
  fireEvent.pointerMove(g, { pointerId: 1, clientY: 190 })
  fireEvent.pointerUp(g, { pointerId: 1, clientY: 190 })
  await settle()
  expect(writes(calls)).toEqual([['PATCH', '/api/batches/2', { version: 4, tasks: [51, 52, 53, 55, 54, 56] }]])
})

test('a task taken out is one edit of the list without it, and the page says it is a plain draft again', async () => {
  const calls = await show({ batch: running() })
  fireEvent.click(takeOut(55)!)
  await settle()
  expect(writes(calls)).toEqual([['PATCH', '/api/batches/2', { version: 4, tasks: [51, 52, 53, 54, 56] }]])
  expect(order()).toEqual([51, 52, 53, 54, 56])
  expect(page().getByRole('status')).toHaveTextContent('55')
})

test("Add a task lists the project's free drafts and appends the ticked ones as one edit", async () => {
  const calls = await show({ batch: running(), drafts: [row(60), row(61), row(62)] })
  fireEvent.click(button('Add a task')!)
  await settle()
  expect(calls.map((c) => c.path)).toContain('/api/tasks?status=draft&batch=none&project=web')
  const ask = screen.getByRole('dialog')
  fireEvent.click(within(ask).getByRole('checkbox', { name: /#62/ }))
  fireEvent.click(within(ask).getByRole('checkbox', { name: /#60/ }))
  fireEvent.click(within(ask).getByRole('button', { name: 'Add' }))
  await settle()
  expect(writes(calls)).toEqual([['PATCH', '/api/batches/2', { version: 4, tasks: [51, 52, 53, 54, 55, 56, 60, 62] }]])
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(order()).toEqual([51, 52, 53, 54, 55, 56, 60, 62])
})

test('an event of one of its tasks reads the batch again, and an event of another task does not', async () => {
  const world: World = { batch: running() }
  const calls = await show(world)
  act(() => FakeEventSource.all[0].send(1, { task_id: 99 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  expect(batchReads(calls)).toHaveLength(1)
  world.batch = view('blocked', [[51, 'verified'], [52, 'verified'], [53, 'blocked']], {}, { needs_you: true, needs: 'retry', needs_task: 53, needs_position: 3 })
  world.tasks = { 53: failedTask() }
  act(() => FakeEventSource.all[0].send(2, { task_id: 53 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  expect(batchReads(calls)).toHaveLength(2)
  expect(within(box()!).getByRole('button', { name: 'Retry' })).toBeInTheDocument()
})

test('the rail shows the pull request and what it holds, and the cost and time summed', async () => {
  await show({ batch: { ...running(), cost_estimate_usd: 1.62, duration_ms: 4140000 } })
  const rail = document.querySelector<HTMLElement>('.rail')!
  expect(within(rail).getByRole('link', { name: '84' })).toHaveAttribute('href', 'https://github.com/acme/web/pull/84')
  expect(rail).toHaveTextContent('cavu/image-attachments')
  expect(rail).toHaveTextContent('1.62')
  expect(rail).toHaveTextContent('1 h 9 min')
  expect(rail.querySelector('.holds')).toHaveTextContent(/1\D+2/)
})

test('on a phone the batch has the same actions at the foot of its page', async () => {
  await show({ batch: running() }, true)
  expect(within(head()).queryAllByRole('button')).toHaveLength(0)
  const foot = document.querySelector<HTMLElement>('.foot-acts')!
  expect(within(foot).getByRole('button', { name: /finish here/i })).toBeInTheDocument()
  expect(within(foot).getByRole('button', { name: /cancel/i })).toBeInTheDocument()
})

test("a read sent before a write that answers after it cannot roll the page back", async () => {
  const world: World = { batch: view('draft', [[51, 'draft']], { start: true }) }
  world.write = () => json(view('running', [[51, 'running']], { cancel: true }, { version: 5 }))
  const late: ((r: Response) => void)[] = []
  const calls = await show(world)
  vi.mocked(fetch).mockImplementationOnce(() => new Promise<Response>((resolve) => late.push(resolve)))
  act(() => FakeEventSource.all[0].send(1, { task_id: 51 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  expect(late).toHaveLength(1)
  fireEvent.click(button('Start')!)
  await settle()
  expect(button('Start')).toBeNull()
  await act(async () => late[0](json(view('draft', [[51, 'draft']], { start: true }))))
  expect(button('Start')).toBeNull()
  expect(within(head()).getByRole('button', { name: /cancel/i })).toBeInTheDocument()
  expect(writes(calls)).toHaveLength(1)
})

test.each([
  ['a stop of the first task, with nothing verified', { cancel: true }, ['Retry', /cancel the batch/i], [/skip/i, /finish/i]],
  ['a stop of the last task not verified', { finish: true, cancel: true }, ['Retry', /finish here/i, /cancel the batch/i], [/skip/i]],
] as const)("%s offers in the task's box only what can allows, and nothing in the head", async (_, can, offered, refused) => {
  const b = { ...failed(), can: { ...none, edit: true, ...can } }
  await show({ batch: b, tasks: { 53: failedTask() } })
  for (const name of offered) expect(within(box()!).getByRole('button', { name })).toBeInTheDocument()
  for (const name of refused) expect(button(name)).toBeNull()
  expect(within(head()).queryAllByRole('button')).toHaveLength(0)
})

test('a running batch whose first task runs offers no Finish here', async () => {
  await show({ batch: running({ edit: true, cancel: true }) })
  expect(button(/finish/i)).toBeNull()
  expect(within(head()).getByRole('button', { name: /cancel/i })).toBeInTheDocument()
})

test('a hold is put back when the batch changes or the held task starts, and nothing is sent for it', async () => {
  const world: World = { batch: running() }
  const calls = await show(world)
  const event = async () => {
    act(() => FakeEventSource.all[0].send(1, { task_id: 53 }))
    await act(() => vi.advanceTimersByTimeAsync(2000))
  }
  fireEvent.click(grip(55)!)
  fireEvent.keyDown(grip(55)!, { key: 'ArrowUp' })
  expect(order()).toEqual([51, 52, 53, 55, 54, 56])
  // Another hand takes task 56 out.
  world.batch = { ...view('running', [[51, 'verified'], [52, 'verified'], [53, 'running'], [54, 'waiting'], [55, 'waiting']], running().can, { pull_request: pr() }), version: 5 }
  await event()
  expect(order()).toEqual([51, 52, 53, 54, 55])
  fireEvent.click(grip(55)!)
  fireEvent.keyDown(grip(55)!, { key: 'Escape' })

  fireEvent.click(grip(54)!)
  fireEvent.keyDown(grip(54)!, { key: 'ArrowDown' })
  world.batch = { ...world.batch, tasks: world.batch.tasks.map((t) => (t.id === 54 ? { ...t, mark: 'running' as const, status: 'running' as const } : t)) }
  await event()
  expect(order()).toEqual([51, 52, 53, 54, 55])
  expect(grip(54)).toBeNull()
  fireEvent.click(grip(55)!)
  expect(grip(55)).toHaveAttribute('aria-pressed', 'true')
  expect(writes(calls)).toEqual([])
})

test("a take-out waits for the write in flight", async () => {
  const answers: ((r: Response) => void)[] = []
  const world: World = { batch: running() }
  world.write = () => undefined
  const calls = await show(world)
  vi.mocked(fetch).mockImplementationOnce(() => new Promise<Response>((resolve) => answers.push(resolve)))
  fireEvent.click(takeOut(55)!)
  fireEvent.click(takeOut(56)!)
  expect(answers).toHaveLength(1)
  expect(writes(calls)).toEqual([])
})

test('a batch gone from the server says so in place of the batch last read', async () => {
  const world: World = { batch: view('draft', [[51, 'draft']], { start: true }) }
  const calls = await show(world)
  // Deleted elsewhere: the write and the read after it are both answered 404.
  world.write = () => json({ error: 'batch 2 does not exist' }, 404)
  world.next = undefined
  const gone = vi.mocked(fetch).getMockImplementation()!
  vi.mocked(fetch).mockImplementation((path, init) =>
    String(path) === '/api/batches/2' ? Promise.resolve(json({ error: 'batch 2 does not exist' }, 404)) : gone(path, init))
  fireEvent.click(button('Start')!)
  await settle()
  expect(screen.queryByRole('heading', { level: 1 })).toBeNull()
  expect(page().getByText('batch 2 does not exist')).toBeInTheDocument()
  expect(writes(calls)).toHaveLength(1)
})

test('a batch whose task waits for no person says what it waits for, and a stop that needs one shows its box instead', async () => {
  const served = 'The usage limit has not reset yet.'
  const waits = view('blocked', [[51, 'verified'], [52, 'blocked'], [53, 'waiting']], { edit: true, finish: true, cancel: true }, { waiting: served, pull_request: pr() })
  await show({ batch: waits })
  expect(document.querySelector('.batch-page > .waitline')).toHaveTextContent(served)
  expect(box()).toBeNull()
  cleanup()

  await show({ batch: { ...failed(), waiting: served }, tasks: { 53: failedTask() } })
  expect(box()).not.toBeNull()
  expect(document.querySelector('.batch-page > .waitline')).toBeNull()
})

test.each([
  ['cannot start', { edit: true, rename: true, delete: true }, true],
  ['can start', { edit: true, rename: true, start: true, delete: true }, false],
])('a draft batch that %s says why only when it cannot', async (_, can, said) => {
  await show({ batch: view('draft', [[51, 'draft']], can) })
  expect(document.querySelector('.cannot-start') !== null).toBe(said)
})

test('an unpriced batch has no dollar amount on either layout', async () => {
  const b = running()
  b.tasks[0].agent = { harness: 'codex', model: 'gpt-test', effort: 'low', model_review: 'gpt-test', model_strong: 'gpt-test' }
  b.tasks[0].turns = 12
  b.tasks[0].tokens = 924
  await show({ batch: { ...b, cost_unavailable: true, cost_missing_sessions: 3 } })
  for (const value of ['gpt-test', 'low', '924']) expect(document.body).toHaveTextContent(value)
  expect(document.body).not.toHaveTextContent('$0.00')
})

test('a small partial estimate is still positive', async () => {
  await show({ batch: { ...running(), cost_estimate_usd: 0.002, cost_missing_sessions: 1 } })
  expect(document.body).toHaveTextContent('<$0.01')
  expect(document.body).not.toHaveTextContent('$0.00')
})
