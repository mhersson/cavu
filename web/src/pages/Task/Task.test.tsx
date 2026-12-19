import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'
import App from '../../App.tsx'
import type { Batch, BatchMark, Status, Task, TaskEvent } from '../../api/types.ts'
import { refreshMs } from '../../components/AddToBatch.tsx'
import { clock } from '../../components/time.ts'
import { FakeEventSource, fakeServer, json, narrow, type Call } from '../../test-server.ts'

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

const base: Task = {
  id: 7,
  project: 'web',
  title: 'Fix the footer',
  body: 'The footer is\ncut off.',
  requester: 'api',
  created_at: '2030-01-02T03:04:00Z',
  status: 'running',
  needs_you: false,
  needs: '',
  needs_you_since: null,
  waiting: '',
  waiting_until: null,
  dependencies: [],
  stop: null,
  questions: [],
  review: null,
  pull_request: null,
  change: null,
  turns: 12,
  duration_ms: 226000,
  cost_estimate_usd: 0.325,
  cost_missing_sessions: 0,
  usage: [],
  budget: { turns: 12, max_turns: 100, minutes: 4, max_minutes: 300 },
  images: [],
  batch: null,
  issue: null,
}

const pull = {
  number: 21,
  url: 'https://example.test/pull/21',
  branch: 'cavu/7',
  head: '0123456789abcdef',
  state: 'open' as const,
  checks: 'passed' as const,
  failed_checks: [],
  ready: true,
}

const change = {
  head_commit: 'fedcba9876543210',
  files_changed: 2,
  diff_stat: [' a.go | 2 ++', ' 1 file changed, 2 insertions(+)'],
  flagged: { workflows: [], instructions: [], large: [] },
}

const stoppedForRetry: Task = {
  ...base,
  status: 'blocked',
  needs_you: true,
  needs: 'retry',
  needs_you_since: '2030-01-02T04:00:00Z',
  stop: { reason: 'ci_failed', explanation: 'x', action: 'retry', resets_at: null },
}

const toTake: Task = {
  ...base,
  status: 'in_review',
  needs_you: true,
  needs: 'take',
  needs_you_since: '2030-01-02T04:00:00Z',
  change,
}

const draft: Task = {
  ...base,
  status: 'draft',
  dependencies: [
    { id: 3, status: 'done' },
    { id: 5, status: 'running' },
  ],
}

const cancelled: Task = { ...draft, status: 'cancelled', restore: 'available' }

const isTask = (c: Call) => c.method === 'GET' && c.path === '/api/tasks/7'
const reads = (calls: Call[]) => calls.filter(isTask)
const patches = (calls: Call[]) => calls.filter((c) => c.method === 'PATCH')

function serve(t: Task, more: (c: Call) => Response | Promise<Response> | undefined = () => undefined) {
  return fakeServer((c) => {
    const answer = more(c)
    if (answer) return answer
    if (isTask(c)) return json(t)
    if (c.path === '/api/tasks?needs_you=true') return json({ tasks: [] })
  })
}

async function settle() {
  for (let i = 0; i < 3; i++) await act(() => vi.advanceTimersByTimeAsync(0))
}

async function show(path = '/tasks/7') {
  vi.useFakeTimers()
  render(
    <MemoryRouter initialEntries={[path]}>
      <App />
    </MemoryRouter>,
  )
  await settle()
}

const cancelButton = () => screen.queryByRole('button', { name: 'Cancel task' })
const button = (name: string) => screen.queryByRole('button', { name })
const headButtons = () => within(document.querySelector<HTMLElement>('.page-head')!).queryAllByRole('button').map((b) => b.textContent)
const field = (name: string) => screen.queryByRole('textbox', { name })
const type = (name: string, value: string) => fireEvent.change(field(name)!, { target: { value } })
const fields = () => ['Title', 'Details', 'Depends on'].map(field)

test('the wait and its end are shown as served', async () => {
  const waiting = 'Waiting for the usage limit to reset'
  serve({ ...base, waiting, waiting_until: '2030-01-02T09:30:00Z' })
  await show()
  const line = screen.getByText(waiting, { exact: false })
  expect(line).toHaveTextContent(clock('2030-01-02T09:30:00Z'))
  expect(screen.queryByRole('article')).toBeNull()
})

test('cancel asks first and sends cancel', async () => {
  const calls = serve(base, (c) => (c.method === 'POST' ? json({ ...base, status: 'cancelled' }) : undefined))
  await show()
  fireEvent.click(cancelButton()!)
  const dialog = screen.getByRole('dialog')
  expect(calls.filter((c) => c.method === 'POST')).toHaveLength(0)

  fireEvent.click(within(dialog).getAllByRole('button')[1])
  await settle()
  const posts = calls.filter((c) => c.method === 'POST')
  expect(posts).toHaveLength(1)
  expect(posts[0].path).toBe('/api/tasks/7/actions')
  expect(posts[0].body).toEqual({ action: 'cancel' })
  expect(posts[0].headers.get('X-CAVU-CSRF')).toBe('1')
  expect(screen.queryByRole('dialog')).toBeNull()
  // the answer is the page's task: a cancelled task offers no cancel
  expect(cancelButton()).toBeNull()
})

test('the dialog closes with nothing sent by its other button and by Escape', async () => {
  const calls = serve(base)
  await show()
  fireEvent.click(cancelButton()!)
  fireEvent.click(within(screen.getByRole('dialog')).getAllByRole('button')[0])
  expect(screen.queryByRole('dialog')).toBeNull()
  fireEvent.click(cancelButton()!)
  fireEvent.keyDown(document, { key: 'Escape' })
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(calls.filter((c) => c.method === 'POST')).toHaveLength(0)
})

test('a draft offers Edit and Start, and a started task neither', async () => {
  serve(draft)
  await show()
  expect(headButtons()).toEqual(['Edit', 'Start', 'Cancel task'])
  cleanup()

  serve(base)
  await show()
  expect(headButtons()).toEqual(['Cancel task'])
})

test.each([
  ['the title', () => type('Title', 'Fix the header'), { title: 'Fix the header' }],
  ['the dependencies', () => type('Depends on', '3, 42'), { depends_on: [3, 42] }],
  ['the body', () => type('Details', ''), { body: '' }],
])('Edit sends only what changed and shows the task it gets back: %s', async (_, change, sent) => {
  const answer = { ...draft, title: 'Fix the footer on every page' }
  const calls = serve(draft, (c) => (c.method === 'PATCH' ? json(answer) : undefined))
  await show()
  fireEvent.click(button('Edit')!)
  change()
  fireEvent.click(button('Save')!)
  await settle()
  const sends = patches(calls)
  expect(sends).toHaveLength(1)
  expect(sends[0].path).toBe('/api/tasks/7')
  expect(sends[0].body).toEqual(sent)
  expect(sends[0].headers.get('X-CAVU-CSRF')).toBe('1')
  expect(screen.getByRole('heading', { level: 1, name: answer.title })).toBeInTheDocument()
  expect(fields()).toEqual([null, null, null])
})

test('Save with nothing changed and Cancel send nothing and end the edit', async () => {
  const calls = serve(draft)
  await show()
  fireEvent.click(button('Edit')!)
  expect(headButtons()).toEqual(['Cancel', 'Save'])
  expect(field('Title')).toHaveValue(draft.title)
  expect(field('Details')).toHaveValue(draft.body)
  expect(field('Depends on')).toHaveValue('3, 5')
  fireEvent.click(button('Save')!)
  await settle()
  expect(fields()).toEqual([null, null, null])
  expect(headButtons()).toEqual(['Edit', 'Start', 'Cancel task'])

  fireEvent.click(button('Edit')!)
  type('Title', 'Fix the header')
  type('Details', '')
  fireEvent.click(button('Cancel')!)
  expect(fields()).toEqual([null, null, null])
  expect(screen.getByRole('heading', { level: 1, name: draft.title })).toBeInTheDocument()
  expect(document.querySelector('.task-body')).toHaveTextContent('cut off.')
  expect(calls.filter((c) => c.method !== 'GET')).toHaveLength(0)
})

test('a draft with no body shows the Details box when Edit is pressed', async () => {
  serve({ ...draft, body: '' })
  await show()
  fireEvent.click(button('Edit')!)
  expect(field('Details')).toHaveValue('')
})

test('the Details box opens twelve rows high on a desktop and eight on a phone, and taller for a longer body', async () => {
  const rows = async (t: Task) => {
    serve(t)
    await show()
    fireEvent.click(button('Edit')!)
    const n = Number(field('Details')!.getAttribute('rows'))
    cleanup()
    return n
  }
  const long = { ...draft, body: Array.from({ length: 20 }, (_, i) => `line ${i + 1}`).join('\n') }
  expect(await rows(draft)).toBe(12)
  expect(await rows(long)).toBeGreaterThan(20)
  narrow(true)
  expect(await rows(draft)).toBe(8)
  expect(await rows(long)).toBeGreaterThan(20)
})

test("a refused edit shows the server's line and keeps what was typed", async () => {
  const line = 'task 42 does not exist'
  const calls = serve(draft, (c) => (c.method === 'PATCH' ? json({ error: line }, 400) : undefined))
  await show()
  fireEvent.click(button('Edit')!)
  type('Title', 'Fix the header')
  type('Depends on', '42')
  fireEvent.click(button('Save')!)
  await settle()
  expect(patches(calls)).toHaveLength(1)
  expect(screen.getByRole('alert')).toHaveTextContent(line)
  expect(field('Title')).toHaveValue('Fix the header')
  expect(field('Depends on')).toHaveValue('42')
  expect(button('Save')).toBeEnabled()
})

test('a read while editing keeps what was typed, and Save measures against the task Edit was pressed on', async () => {
  let now = draft
  const calls = serve(draft, (c) => (isTask(c) || c.method === 'PATCH' ? json(now) : undefined))
  await show()
  fireEvent.click(button('Edit')!)
  type('Details', 'The footer is cut off on a phone.')
  now = { ...draft, title: 'Fix the footer and the header' }
  const before = reads(calls).length
  act(() => FakeEventSource.all[0].send(1, { task_id: 7 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  await settle()
  expect(reads(calls)).toHaveLength(before + 1)
  expect(field('Title')).toHaveValue(draft.title)
  expect(field('Details')).toHaveValue('The footer is cut off on a phone.')

  fireEvent.click(button('Save')!)
  await settle()
  expect(patches(calls).map((c) => c.body)).toEqual([{ body: 'The footer is cut off on a phone.' }])
})

test('Start sends start and shows the task it gets back', async () => {
  const calls = serve(draft, (c) => (c.method === 'POST' ? json({ ...draft, status: 'queued' }) : undefined))
  await show()
  fireEvent.click(button('Start')!)
  await settle()
  const posts = calls.filter((c) => c.method === 'POST')
  expect(posts).toHaveLength(1)
  expect(posts[0].path).toBe('/api/tasks/7/actions')
  expect(posts[0].body).toEqual({ action: 'start' })
  expect(posts[0].headers.get('X-CAVU-CSRF')).toBe('1')
  expect(headButtons()).toEqual(['Cancel task'])
})

test('on a phone a draft offers Start, Edit and Cancel task at the foot, and an edit Save and Cancel', async () => {
  narrow(true)
  serve(draft)
  await show()
  const offered = () =>
    screen
      .getAllByRole('button')
      .map((b) => b.textContent)
      .filter((n) => ['Start', 'Edit', 'Cancel task', 'Save', 'Cancel'].includes(n ?? ''))
  expect(offered()).toEqual(['Start', 'Edit', 'Cancel task'])
  expect(headButtons()).toEqual([])

  fireEvent.click(button('Edit')!)
  expect(offered()).toEqual(['Save', 'Cancel'])
  expect(headButtons()).toEqual([])
  expect(fields().every((f) => f !== null)).toBe(true)
})

test.each([false, true])('restore returns the draft controls in the same action area (phone: %s)', async (phone) => {
  narrow(phone)
  const calls = serve(cancelled, (c) => c.method === 'POST' ? json(draft) : undefined)
  await show()

  const area = within(document.querySelector<HTMLElement>(phone ? '.foot-acts' : '.page-head')!)
  const restore = area.getByRole('button', { name: 'Restore to draft' })
  const restoreStyle = restore.className
  expect(area.getAllByRole('button')).toEqual([restore])
  fireEvent.click(restore)
  await settle()

  expect(calls.filter((c) => c.method === 'POST')).toMatchObject([{ path: '/api/tasks/7/actions', body: { action: 'restore' } }])
  expect(area.getByRole('button', { name: 'Cancel task' }).className).toBe(restoreStyle)
  expect(area.getByRole('button', { name: 'Start' })).toBeEnabled()
  expect(area.getByRole('button', { name: 'Edit' })).toBeEnabled()
  expect(button('Restore to draft')).toBeNull()
})

test.each([
  ['start', draft, () => fireEvent.click(button('Start')!)],
  ['restore', cancelled, () => fireEvent.click(button('Restore to draft')!)],
  ['retry', stoppedForRetry, () => fireEvent.click(screen.getByRole('button', { name: 'Retry' }))],
  ['cancel', base, () => {
    fireEvent.click(cancelButton()!)
    fireEvent.click(within(screen.getByRole('dialog')).getAllByRole('button')[1])
  }],
  ['the recorded merge', toTake, () => fireEvent.click(screen.getByRole('button', { name: 'Record the merge' }))],
])('a refused action shows the server\'s line and reads the task again: %s', async (_, t, act1) => {
  const line = 'that was decided a moment ago'
  const calls = serve(t, (c) => (c.method === 'POST' ? json({ error: line }, 400) : undefined))
  await show()
  const before = reads(calls).length
  act1()
  await settle()
  expect(screen.getByRole('alert')).toHaveTextContent(line)
  expect(screen.queryByRole('dialog')).toBeNull()
  const post = calls.findIndex((c) => c.method === 'POST')
  expect(calls.slice(post + 1).some(isTask)).toBe(true)
  expect(reads(calls).length).toBeGreaterThan(before)
})

// jsdom lays nothing out: here a paragraph takes a line per 60 characters, and the fold shows six lines.
function layOut() {
  const line = 20
  const height = (el: Element) =>
    line * (el.textContent ?? '').split('\n').reduce((n, p) => n + Math.max(1, Math.ceil(p.length / 60)), 0)
  vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockImplementation(function (this: Element) {
    return height(this)
  })
  vi.spyOn(Element.prototype, 'clientHeight', 'get').mockImplementation(function (this: Element) {
    return this.classList.contains('fold') ? Math.min(height(this), 6 * line) : height(this)
  })
}

const longBody = Array.from({ length: 12 }, (_, i) => `Step ${i + 1} of what done looks like.`).join('\n')
const body = () => document.querySelector<HTMLElement>('.task-body > div')!
const hidden = () => body().scrollHeight - body().clientHeight
const toggle = () => screen.queryAllByRole('button').find((b) => b.getAttribute('aria-controls') === body().id) ?? null

test.each([
  ['a desktop', false],
  ['a phone', true],
])('on %s a started task with a long body shows its first lines and a button that shows it whole and folds it again', async (_, phone) => {
  layOut()
  narrow(phone)
  serve({ ...base, body: longBody })
  await show()
  expect(body()).toHaveTextContent('Step 12')
  expect(hidden()).toBeGreaterThan(0)
  expect(toggle()).toHaveAttribute('aria-expanded', 'false')

  toggle()!.focus()
  expect(toggle()).toHaveFocus()
  fireEvent.click(toggle()!)
  expect(hidden()).toBe(0)
  expect(toggle()).toHaveAttribute('aria-expanded', 'true')

  fireEvent.click(toggle()!)
  expect(hidden()).toBeGreaterThan(0)
  expect(toggle()).toHaveAttribute('aria-expanded', 'false')
})

test('a started task folds one long paragraph by the lines it wraps to', async () => {
  layOut()
  serve({ ...base, body: 'The footer is cut off on a phone. '.repeat(20) })
  await show()
  expect(hidden()).toBeGreaterThan(0)
  expect(toggle()).toHaveAttribute('aria-expanded', 'false')
})

test.each([
  ['a started task with a short body', base],
  ['a draft with a long body', { ...draft, body: longBody }],
])('%s shows its whole body and no button for it', async (_, t) => {
  layOut()
  serve(t)
  await show()
  expect(body()).toHaveTextContent(t.body.split('\n').at(-1)!)
  expect(hidden()).toBe(0)
  expect(toggle()).toBeNull()
  expect(screen.queryAllByRole('button').filter((b) => b.hasAttribute('aria-expanded'))).toEqual([])
})

test('a body shown whole stays whole while the task changes under the page, and a new visit starts folded', async () => {
  layOut()
  let now: Task = { ...base, body: longBody }
  const calls = serve(now, (c) => (isTask(c) ? json(now) : undefined))
  await show()
  fireEvent.click(toggle()!)
  now = { ...now, status: 'in_review', turns: 30 }
  const before = reads(calls).length
  act(() => FakeEventSource.all[0].send(1, { task_id: 7 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  await settle()
  expect(reads(calls)).toHaveLength(before + 1)
  expect(hidden()).toBe(0)
  expect(toggle()).toHaveAttribute('aria-expanded', 'true')

  cleanup()
  await show()
  expect(hidden()).toBeGreaterThan(0)
  expect(toggle()).toHaveAttribute('aria-expanded', 'false')
})

test('the body renders headings and lists', async () => {
  serve({ ...base, body: '# Goal\n\nThe footer is cut off.\n\n## Steps\n\n- one\n  - one and a half\n- two\n\n1. first\n2. second' })
  await show()
  const shown = document.querySelector<HTMLElement>('.task-body')!
  expect(within(shown).getAllByRole('heading').map((h) => h.tagName)).toEqual(['H2', 'H3'])
  const lists = within(shown).getAllByRole('list')
  expect(lists.map((l) => [l.tagName, l.querySelectorAll(':scope > li').length])).toEqual([
    ['UL', 2],
    ['UL', 1],
    ['OL', 2],
  ])
  expect(lists[1].parentElement!.tagName).toBe('LI')
})

test('a draft that starts folds its long body', async () => {
  layOut()
  const long = { ...draft, body: longBody }
  serve(long, (c) => (c.method === 'POST' ? json({ ...long, status: 'queued' }) : undefined))
  await show()
  expect(toggle()).toBeNull()
  fireEvent.click(button('Start')!)
  await settle()
  expect(hidden()).toBeGreaterThan(0)
  expect(toggle()).toHaveAttribute('aria-expanded', 'false')
})

test('a task with no pull request shows no pull request section', async () => {
  serve(base)
  await show()
  expect(screen.queryByRole('heading', { level: 3, name: 'Pull request' })).toBeNull()
})

test('a task with a pull request shows its section', async () => {
  serve({ ...base, pull_request: pull })
  await show()
  expect(screen.getByRole('heading', { level: 3, name: 'Pull request' })).toBeInTheDocument()
})

test('an event about the task reads it again, and one about another task does not', async () => {
  const calls = serve(base)
  await show()
  const first = reads(calls).length
  act(() => FakeEventSource.all[0].send(1, { task_id: 8 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  await settle()
  expect(reads(calls)).toHaveLength(first)

  act(() => FakeEventSource.all[0].send(2, { task_id: 7 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  await settle()
  expect(reads(calls)).toHaveLength(first + 1)
  expect(FakeEventSource.all).toHaveLength(1)
})

test('a reconnect reads the task again', async () => {
  const calls = serve(base)
  await show()
  const first = reads(calls).length
  const es = FakeEventSource.all[0]
  act(() => es.open())
  act(() => es.open())
  await settle()
  expect(reads(calls)).toHaveLength(first + 1)
})

test('a task the server does not find shows the server\'s line', async () => {
  const line = 'no such task'
  serve(base, (c) => (isTask(c) ? json({ error: line }, 404) : undefined))
  await show()
  expect(screen.getByText(line)).toBeInTheDocument()
  expect(screen.queryByRole('heading', { level: 1 })).toBeNull()
})

test('the money meters show only when served', async () => {
  serve(base)
  await show()
  expect(screen.getAllByRole('meter')).toHaveLength(2)
  cleanup()

  serve({ ...base, budget: { ...base.budget, usd: 1, max_usd: 5, day_usd: 2, max_day_usd: 20 } })
  await show()
  const meters = screen.getAllByRole('meter')
  expect(meters).toHaveLength(4)
  expect(meters.map((m) => m.getAttribute('aria-valuenow'))).toEqual(['12', '4', '1', '2'])
  expect(meters.map((m) => m.getAttribute('aria-valuemax'))).toEqual(['100', '300', '5', '20'])
})

test('a meter past its cap stays full', async () => {
  serve({ ...base, budget: { ...base.budget, turns: 150 } })
  await show()
  const fill = screen.getAllByRole('meter')[0].firstElementChild as HTMLElement
  expect(fill.style.width).toBe('100%')
})

test.each([false, true])('a done task offers no restore action (phone: %s)', async (phone) => {
  narrow(phone)
  serve({ ...base, status: 'done' })
  await show()
  expect(headButtons()).toEqual([])
  expect(button('Restore to draft')).toBeNull()
})

test('restore waits for the cancelled run to finish releasing its resources', async () => {
  serve({ ...cancelled, restore: 'pending' })
  await show()
  expect(within(document.querySelector<HTMLElement>('.page-head')!).getByRole('button')).toBeDisabled()
})

test('a delayed restore response cannot replace the draft received after cleanup', async () => {
  let release!: (r: Response) => void
  const pending = new Promise<Response>((resolve) => { release = resolve })
  let current = cancelled
  serve(cancelled, (c) => c.method === 'POST' ? pending : isTask(c) ? json(current) : undefined)
  await show()
  fireEvent.click(button('Restore to draft')!)
  current = { ...draft, last_event_id: 4 }
  act(() => FakeEventSource.all[0].send(4, { task_id: 7 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  await settle()
  expect(button('Edit')).toBeInTheDocument()

  release(json({ ...cancelled, restore: 'pending', last_event_id: 3 }))
  await settle()
  expect(button('Start')).toBeEnabled()
})

test('a removed project’s cancelled task offers no restore action', async () => {
  serve({ ...cancelled, restore: undefined })
  await show()
  expect(button('Restore to draft')).toBeNull()
})

test('a task that is running offers cancel', async () => {
  serve(base)
  await show()
  expect(cancelButton()).not.toBeNull()
})

test('the usage table has a row per model and a dependency links to its page', async () => {
  serve({
    ...base,
    usage: [{ source: 'proxy', model: 'claude-opus-5', input: 1930000, output: 61000, cache_read: 5, cache_write: 812, cost_estimate_usd: 1 }],
    dependencies: [{ id: 3, status: 'done' }],
  })
  await show()
  const rows = screen.getAllByRole('row')
  expect(rows).toHaveLength(2)
  expect(within(rows[1]).getAllByRole('cell').map((c) => c.textContent)).toEqual(['opus-5', '1.93 M', '61 k', '5', '812'])
  expect(screen.getByRole('link', { name: /3/ })).toHaveAttribute('href', '/tasks/3')
})

test('on a phone the rail\'s sections fold and only those with something show', async () => {
  narrow(true)
  serve({ ...base, pull_request: pull })
  await show()
  const folds = [...document.querySelectorAll('details.acc')]
  expect(folds.map((d) => d.querySelector('summary')!.textContent)).toEqual(['Pull request', 'Cost and use'])
  expect(screen.queryByRole('heading', { level: 3, name: 'Change' })).toBeNull()
  expect(cancelButton()).not.toBeNull()
  expect(screen.getAllByRole('button', { name: 'Cancel task' })).toHaveLength(1)
})

test('the sessions without a cost are counted only when there are some', async () => {
  serve(base)
  await show()
  expect(document.querySelector('p.small')).toBeNull()
  cleanup()

  serve({ ...base, cost_missing_sessions: 1 })
  await show()
  expect(document.querySelector('p.small')).toHaveTextContent('1')
})

const ev = (id: number, type: string, actor: TaskEvent['actor'] = 'engine'): TaskEvent => ({
  id,
  task_id: 7,
  run_id: 1,
  at: '2030-01-02T03:04:05Z',
  type,
  actor,
  payload: {},
  text: `${type} ${id}`,
})

const eventsQuery = (c: Call) => {
  const u = new URL(c.path, 'http://cavu.test')
  return u.pathname === '/api/tasks/7/events' ? Object.fromEntries(u.searchParams) : null
}
// The query of each request for the task's events, in order.
const eventReads = (calls: Call[]) => calls.map(eventsQuery).filter((q) => q !== null)

// answer gives the events for a request's query.
function serveEvents(answer: (q: Record<string, string>) => TaskEvent[]) {
  return serve(base, (c) => {
    const q = eventsQuery(c)
    return q ? json({ events: answer(q) }) : undefined
  })
}

const foldOf = () => document.querySelector<HTMLDetailsElement>('.tl > details')!

test("the page asks for events without the agent's steps first", async () => {
  const full = Array.from({ length: 1000 }, (_, i) => ev(i + 1, 'pr_observed', 'runner'))
  const calls = serveEvents((q) => (q.after === undefined ? full : q.after === '1000' ? [ev(1001, 'pr_observed', 'runner')] : []))
  await show()
  expect(eventReads(calls)).toEqual([
    { agent: 'false', limit: '1000' },
    { agent: 'false', limit: '1000', after: '1000' },
  ])
  expect(screen.getByText('pr_observed 1001')).toBeInTheDocument()
})

test("opening a fold reads the agent's steps of that stretch", async () => {
  const opening = [ev(1, 'run_started'), ev(10, 'session_started'), ev(500, 'session_ended', 'runner'), ev(501, 'verify_started')]
  // every event after the start: the agent's steps, the session's end, and more past it
  const after = Array.from({ length: 600 }, (_, i) => i + 11).map((id) => opening.find((e) => e.id === id) ?? ev(id, 'agent_tool', 'agent'))
  const calls = serveEvents((q) => (q.agent === 'false' ? opening : after.filter((e) => e.id > Number(q.after)).slice(0, 200)))
  await show()
  expect(eventReads(calls)).toHaveLength(1)
  expect(foldOf().open).toBe(false)

  const toggle = () => fireEvent.click(foldOf().querySelector('summary')!)
  toggle()
  await settle()
  expect(eventReads(calls).slice(1)).toEqual([{ after: '10' }, { after: '210' }, { after: '410' }])
  expect(foldOf().querySelectorAll('.ev')).toHaveLength(489)
  expect(foldOf().querySelector('summary')).toHaveTextContent(/^489 /)
  expect(screen.queryByText('agent_tool 502')).toBeNull()

  toggle()
  toggle()
  await settle()
  expect(foldOf().open).toBe(true)
  expect(eventReads(calls)).toHaveLength(4)
})

test('opening a completed Codex session reads past the reservations and counts only agent steps', async () => {
  const events = [
    ev(1, 'session_started'),
    ev(2, 'thread_bound'),
    ev(3, 'agent_started', 'runner'),
    ...Array.from({ length: 100 }, (_, i) => [ev(4 + i * 2, 'turn_reserved'), ev(5 + i * 2, 'agent_tool', 'agent')]).flat(),
    ev(204, 'session_ended', 'runner'),
  ]
  const calls = serveEvents((q) => q.agent === 'false'
    ? events.filter((e) => e.actor !== 'agent')
    : events.filter((e) => e.id > Number(q.after)).slice(0, 200))
  await show()
  expect(foldOf().open).toBe(false)
  expect(document.querySelectorAll('.tl > .ev')).toHaveLength(2)

  fireEvent.click(foldOf().querySelector('summary')!)
  await settle()
  expect(eventReads(calls).slice(1)).toEqual([{ after: '1' }, { after: '201' }])
  expect(foldOf().querySelectorAll('.ev')).toHaveLength(202)
  expect(foldOf().querySelector('summary')).toHaveTextContent(/^100 /)
  expect(within(foldOf()).getByText('agent_tool 203')).toBeInTheDocument()
})

test("the live session's steps are read with the page", async () => {
  const calls = serveEvents((q) =>
    q.agent === 'false' ? [ev(1, 'run_started'), ev(5, 'session_started')] : q.after === '5' ? [ev(6, 'agent_tool', 'agent'), ev(7, 'agent_text', 'agent')] : [],
  )
  await show()
  expect(eventReads(calls)).toEqual([{ agent: 'false', limit: '1000' }, { after: '5' }])
  expect(foldOf().open).toBe(true)
  expect(within(foldOf()).getByText('agent_text 7')).toBeInTheDocument()
})

test('a new event appears without a reload', async () => {
  const calls = serveEvents((q) => (q.agent === 'false' ? [ev(1, 'run_started'), ev(2, 'prepared', 'runner')] : q.after === '2' ? [ev(4, 'verify_started')] : []))
  await show()
  act(() => FakeEventSource.all[0].send(3, { task_id: 8 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  await settle()
  expect(eventReads(calls)).toHaveLength(1)

  const before = reads(calls).length
  act(() => FakeEventSource.all[0].send(4, { task_id: 7 }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  await settle()
  expect(reads(calls)).toHaveLength(before + 1)
  expect(eventReads(calls).slice(1)).toEqual([{ after: '2', limit: '1000' }])
  expect(screen.getByText('verify_started 4')).toBeInTheDocument()
})

test('a reconnect reads the events after the newest', async () => {
  const calls = serveEvents((q) => (q.agent === 'false' ? [ev(1, 'run_started'), ev(2, 'prepared', 'runner')] : q.after === '2' ? [ev(3, 'verify_started')] : []))
  await show()
  const es = FakeEventSource.all[0]
  act(() => es.open())
  act(() => es.open())
  await settle()
  expect(eventReads(calls)).toEqual([{ agent: 'false', limit: '1000' }, { after: '2', limit: '1000' }])
  expect(screen.getByText('verify_started 3')).toBeInTheDocument()
})

// Task 7 in batch 3, whose tasks run in the order of ids; a test may change either view between reads.
const none = { edit: false, rename: false, start: false, skip: false, finish: false, cancel: false, delete: false }
const place = { id: 3, name: 'Image attachments', position: 2, size: 3 }
const statusOf = (m: BatchMark): Status => (m === 'verified' ? 'in_review' : m === 'waiting' ? 'draft' : m)

function batchOf(marks: BatchMark[], more: Partial<Batch> = {}, ids = [5, 7, 9]): Batch {
  return {
    id: 3, project: 'web', name: place.name, status: 'running', version: 4, size: ids.length, verified: marks.filter((m) => m === 'verified').length, marks,
    needs_you: false, needs: '', needs_you_since: null, needs_task: null, needs_position: null, stop_reason: '', task_ids: ids, waiting: '',
    pull_request_ready: false, created_at: '2030-01-02T03:00:00Z', started_at: '2030-01-02T03:10:00Z',
    tasks: ids.map((id, i) => ({
      id, project: 'web', title: `Task ${id}`, status: statusOf(marks[i]), needs_you: false, needs: '', needs_you_since: null, stop_reason: '', waiting: '',
      waiting_until: null, pull_request_ready: false, created_at: '2030-01-02T03:00:00Z', batch: { ...place, position: i + 1, size: ids.length }, excerpt: '',
      image_count: 0, depends_on: [], issue: null, mark: marks[i], duration_ms: 0,
    })),
    complete: false, pull_request: null, branch: 'cavu/image-attachments', can: none, duration_ms: 0, cost_estimate_usd: 0, cost_missing_sessions: 0, ...more,
  }
}

const unstarted = () => batchOf(['draft', 'draft', 'draft'], { status: 'draft', started_at: null, can: { ...none, edit: true, rename: true, start: true, delete: true } })
const memberDraft: Task = { ...base, status: 'draft', batch: place }
const isBatch = (c: Call) => c.method === 'GET' && c.path === '/api/batches/3'
const batchReads = (calls: Call[]) => calls.filter(isBatch)
const bar = () => document.querySelector<HTMLElement>('.batch-bar')
const hrefs = (el: HTMLElement) => within(el).getAllByRole('link').map((a) => a.getAttribute('href'))
const taskPage = () => within(document.querySelector<HTMLElement>('.task-page')!)

function serveMember(world: { task: Task; batch: Batch }, more: (c: Call) => Response | undefined = () => undefined) {
  return serve(world.task, (c) => more(c) ?? (isTask(c) ? json(world.task) : isBatch(c) ? json(world.batch) : undefined))
}

test.each([
  [[7, 5, 9], ['/batches/3', '/tasks/5']],
  [[5, 7, 9], ['/tasks/5', '/batches/3', '/tasks/9']],
  [[5, 9, 7], ['/tasks/9', '/batches/3']],
])("a member shows its place in its batch, with the tasks before and after it in the batch's order: %j", async (ids, links) => {
  const position = ids.indexOf(7) + 1
  const calls = serveMember({ task: { ...memberDraft, batch: { ...place, position } }, batch: batchOf(['draft', 'draft', 'draft'], { status: 'draft', started_at: null }, ids) })
  await show()
  expect(hrefs(bar()!)).toEqual(links)
  expect(bar()).toHaveTextContent(new RegExp(`${position}\\D+3`))
  expect(batchReads(calls)).toHaveLength(1)
})

test("a plain task's page asks for no batch and shows nothing of one", async () => {
  const calls = serve(draft)
  await show()
  expect(bar()).toBeNull()
  expect(calls.filter((c) => c.path.startsWith('/api/batches'))).toHaveLength(0)
  expect(document.querySelector('a[href^="/batches/"]')).toBeNull()
  expect(headButtons()).toEqual(['Edit', 'Start', 'Cancel task'])
  fireEvent.click(button('Edit')!)
  expect(fields().every((f) => f !== null)).toBe(true)
})

test.each([
  ['a draft batch', false, unstarted],
  ['a draft batch on a phone', true, unstarted],
  ['a started batch', false, () => batchOf(['running', 'waiting', 'waiting'], { can: { ...none, edit: true, cancel: true } })],
])('a member that has not started in %s is edited and taken out, with no Start, no Cancel task and no Depends on', async (_, phone, batch) => {
  narrow(phone)
  serveMember({ task: memberDraft, batch: batch() })
  await show()
  const area = within(document.querySelector<HTMLElement>(phone ? '.foot-acts' : '.page-head')!)
  expect(area.getAllByRole('button').map((b) => b.textContent)).toEqual(['Edit', 'Take out of the batch'])
  expect(button('Start')).toBeNull()
  expect(cancelButton()).toBeNull()
  // It says it starts with its batch, as task 2 of 3.
  expect(document.querySelector('.waitline')).toHaveTextContent(/2\D+3/)

  fireEvent.click(button('Edit')!)
  expect(fields().map((f) => f !== null)).toEqual([true, true, false])
})

test('Take out of the batch is one edit of its list without the task and with the version read, after which the page is a plain draft that says so', async () => {
  const world = { task: memberDraft, batch: unstarted() }
  const calls = serveMember(world, (c) => {
    if (c.method !== 'PATCH') return undefined
    world.task = { ...memberDraft, batch: null }
    return json({ ...world.batch, version: 5, task_ids: [5, 9] })
  })
  await show()
  fireEvent.click(button('Take out of the batch')!)
  await settle()
  expect(patches(calls).map((c) => [c.path, c.body])).toEqual([['/api/batches/3', { version: 4, tasks: [5, 9] }]])
  expect(headButtons()).toEqual(['Edit', 'Add to batch', 'Start', 'Cancel task'])
  expect(bar()).toBeNull()
  expect(within(taskPage().getByRole('status')).getByRole('link')).toHaveAttribute('href', '/batches/3')
})

test.each([409, 400])('a take-out the server answers %i says so, reads the task and its batch again, and is not sent again', async (code) => {
  const calls = serveMember({ task: memberDraft, batch: unstarted() }, (c) => (c.method === 'PATCH' ? json({ error: 'refused' }, code) : undefined))
  await show()
  const tasks = reads(calls).length
  const batches = batchReads(calls).length
  fireEvent.click(button('Take out of the batch')!)
  await settle()
  expect(patches(calls)).toHaveLength(1)
  expect(taskPage().getByRole('alert')).toBeInTheDocument()
  expect(reads(calls)).toHaveLength(tasks + 1)
  expect(batchReads(calls)).toHaveLength(batches + 1)
  expect(button('Take out of the batch')).not.toBeNull()
})

const stoppedMember: Task = { ...stoppedForRetry, batch: place }

test.each([
  ['running', { ...base, batch: place }, 'running'],
  ['stopped', stoppedMember, 'blocked'],
] as const)("a member that has started (%s) offers no Cancel task of its own and points to its batch's page", async (_, task, mark) => {
  serveMember({ task, batch: batchOf(['verified', mark, 'waiting'], { can: { ...none, edit: true, finish: true, cancel: true } }) })
  await show()
  expect(cancelButton()).toBeNull()
  expect(headButtons()).toEqual([])
  expect(button('Retry') !== null).toBe(task.needs === 'retry')
  expect(within(document.querySelector<HTMLElement>('.waitline')!).getByRole('link')).toHaveAttribute('href', '/batches/3')
})

test.each(['review', 'take'] as const)('a verified member offers no %s of its own and says it is verified', async (needs) => {
  const task: Task = { ...base, status: 'in_review', needs_you: true, needs, needs_you_since: '2030-01-02T04:00:00Z', pull_request: pull, change, batch: place }
  serveMember({ task, batch: batchOf(['verified', 'verified', 'waiting'], { pull_request: pull, can: { ...none, edit: true, finish: true, cancel: true } }) })
  await show()
  expect(screen.queryByRole('article')).toBeNull()
  expect(cancelButton()).toBeNull()
  expect(document.querySelector('.task-meta .st')).toHaveClass('verified')
  // Its own line, not the one that sends a started task to its batch's page.
  expect(document.querySelector('.waitline')).not.toBeNull()
  expect(document.querySelector('.waitline a')).toBeNull()
})

test.each([
  ['verified', false],
  ['running', true],
  ['blocked', true],
  ['waiting', true],
] as const)("a member's pull request is its batch's and says what it holds, and whether the task is not in it yet: %s", async (mark, out) => {
  const own = mark === 'verified' ? pull.head : ''
  serveMember({
    task: { ...base, status: statusOf(mark), pull_request: { ...pull, head: own, ready: false }, batch: place },
    batch: batchOf(['verified', mark, 'waiting'], { pull_request: { ...pull, ready: false } }),
  })
  await show()
  const section = screen.getByRole('heading', { level: 3, name: 'Pull request' }).closest('section')!
  expect(section.querySelector('.holds')).toHaveTextContent(mark === 'verified' ? /^\D*1\D+2\D*$/ : /^\D*1\D*$/)
  expect(section.querySelector('p.small') !== null).toBe(out)
  if (out) expect(section.querySelector('p.small')).toHaveTextContent(/2/)
  expect([...section.querySelectorAll('code')].every((c) => c.textContent !== '')).toBe(true)
})

test.each([
  ['a draft', memberDraft, true],
  ['a started task', { ...base, batch: place }, false],
])("the pencil's address opens %s straight into Edit only when it is a draft", async (_, task, open) => {
  serveMember({ task, batch: batchOf([task.status === 'draft' ? 'draft' : 'running', 'draft', 'draft'], { status: 'draft', started_at: null }) })
  await show('/tasks/7?edit=1')
  expect(field('Title') !== null).toBe(open)
})

test('an event of another task of its batch reads the task and its batch again, and one of a task outside it does not', async () => {
  const calls = serveMember({ task: { ...base, batch: place }, batch: batchOf(['verified', 'running', 'waiting']) })
  await show()
  const counts = () => [reads(calls).length, batchReads(calls).length]
  const [tasks, batches] = counts()
  const send = async (id: number, task: number) => {
    act(() => FakeEventSource.all[0].send(id, { task_id: task }))
    await act(() => vi.advanceTimersByTimeAsync(2000))
    await settle()
  }
  await send(1, 99)
  expect(counts()).toEqual([tasks, batches])
  // Its wait and its batch's pull request follow the batch's other tasks.
  await send(2, 5)
  expect(counts()).toEqual([tasks + 1, batches + 1])
  await send(3, 7)
  expect(counts()).toEqual([tasks + 2, batches + 2])
})

test('a cancelled task of an ended batch offers Restore to draft and sends nobody to its batch', async () => {
  const task: Task = { ...base, status: 'cancelled', restore: 'available', batch: place }
  serveMember({ task, batch: batchOf(['verified', 'cancelled'], { status: 'cancelled', can: none }, [5, 7]) })
  await show()
  expect(headButtons()).toEqual(['Restore to draft'])
  expect(document.querySelector('.waitline')).toBeNull()
})

// Add to batch: task 7 as a free draft, and the draft batches of its project; a write appends as the server does.
const free: Task = { ...base, status: 'draft', dependencies: [] }
const draftsPath = '/api/batches?status=draft&project=web'
const shelved = (id: number, name: string, ids: number[], version = 4) =>
  batchOf(ids.map(() => 'draft'), { id, name, status: 'draft', started_at: null, version, can: { ...none, edit: true, rename: true, start: true, delete: true } }, ids)
type Shelf = { task: Task; drafts: Batch[]; write?: (c: Call) => Response | undefined }

function serveShelf(world: Shelf) {
  return serve(world.task, (c) => {
    if (isTask(c)) return json(world.task)
    if (c.path === '/api/projects') return json({ projects: [{ id: 1, name: 'web' }] })
    if (c.path === '/api/tasks?status=draft&batch=none&project=web') return json({ tasks: [{ ...world.task, excerpt: '', image_count: 0 }] })
    if (c.method === 'GET' && c.path === draftsPath) return json({ batches: world.drafts })
    const m = /^\/api\/batches\/(\d+)$/.exec(c.path)
    const b = m && world.drafts.find((x) => x.id === Number(m[1]))
    if (!b) return undefined
    if (c.method === 'GET') return json(b)
    const answer = world.write?.(c)
    if (answer) return answer
    const sent = c.body as { version: number; tasks: number[] }
    if (sent.version !== b.version) return json({ error: 'the batch has changed since it was read' }, 409)
    const next = shelved(b.id, b.name, sent.tasks, b.version + 1)
    world.drafts = world.drafts.map((x) => (x.id === b.id ? next : x))
    world.task = { ...world.task, batch: { id: b.id, name: b.name, position: sent.tasks.indexOf(7) + 1, size: sent.tasks.length } }
    return json(next)
  })
}

const chooser = () => within(screen.getByRole('dialog'))
const radio = (name: string) => chooser().getByRole('radio', { name: new RegExp(name) })
const add = () => chooser().queryByRole('button', { name: 'Add' })
async function openChooser() {
  fireEvent.click(button('Add to batch')!)
  await settle()
}
const event = async (id: number, task: number) => {
  act(() => FakeEventSource.all[0].send(id, { task_id: task }))
  await act(() => vi.advanceTimersByTimeAsync(2000))
  await settle()
}

test.each([
  ['a free draft', free, true],
  ['a draft that depends on other tasks', draft, false],
  ['a draft in a batch', memberDraft, false],
  ['a started task', base, false],
  ['a cancelled task', cancelled, false],
])('%s offers Add to batch only when it can join one', async (_, task, offered) => {
  serveMember({ task, batch: unstarted() })
  await show()
  expect(button('Add to batch') !== null).toBe(offered)
})

test('on a phone a free draft offers Add to batch at the foot', async () => {
  narrow(true)
  serveShelf({ task: free, drafts: [] })
  await show()
  const foot = within(document.querySelector<HTMLElement>('.foot-acts')!)
  expect(foot.getAllByRole('button').map((b) => b.textContent)).toEqual(['Start', 'Edit', 'Add to batch', 'Cancel task'])
})

test("Add to batch lists the project's draft batches and appends the task once to the one picked, keeping its order, then shows its place", async () => {
  const world: Shelf = { task: free, drafts: [shelved(3, 'Image attachments', [5, 9]), shelved(4, 'Release notes', [11])] }
  const calls = serveShelf(world)
  await show()
  await openChooser()
  expect(calls.filter((c) => c.path.startsWith('/api/batches?')).map((c) => c.path)).toEqual([draftsPath])
  expect(chooser().getAllByRole('radio').map((r) => r.closest('label')!.querySelector('.pk-t')!.textContent)).toEqual(['Image attachments', 'Release notes'])
  expect(add()).toBeDisabled()

  fireEvent.click(radio('Image attachments'))
  fireEvent.click(add()!)
  fireEvent.click(add()!)
  await settle()
  expect(patches(calls).map((c) => [c.path, c.body])).toEqual([['/api/batches/3', { version: 4, tasks: [5, 9, 7] }]])
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(bar()).toHaveTextContent(/3\D+3 in Image attachments/)
  expect(hrefs(bar()!)).toEqual(['/tasks/9', '/batches/3'])
  expect(taskPage().getByRole('status')).toHaveTextContent(/3\D+3/)
  expect(headButtons()).toEqual(['Edit', 'Take out of the batch'])
})

test('dismissing the chooser by Cancel or Escape sends nothing and leaves the task as it was', async () => {
  const calls = serveShelf({ task: free, drafts: [shelved(3, 'Image attachments', [5, 9])] })
  await show()
  await openChooser()
  fireEvent.click(radio('Image attachments'))
  fireEvent.click(chooser().getByRole('button', { name: 'Cancel' }))
  expect(screen.queryByRole('dialog')).toBeNull()

  await openChooser()
  fireEvent.click(radio('Image attachments'))
  fireEvent.keyDown(document, { key: 'Escape' })
  await settle()
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(calls.filter((c) => c.method !== 'GET')).toHaveLength(0)
  expect(bar()).toBeNull()
  expect(button('Add to batch')).not.toBeNull()
})

test.each([
  ['no draft batch', []],
  ['only full draft batches', [shelved(3, 'Image attachments', Array.from({ length: 50 }, (_, i) => 100 + i))]],
])('a project with %s offers no batch to pick, and New batch with the task ticked', async (_, drafts) => {
  const calls = serveShelf({ task: free, drafts })
  await show()
  await openChooser()
  expect(chooser().queryAllByRole('radio', { checked: false }).filter((r) => !(r as HTMLInputElement).disabled)).toHaveLength(0)
  expect(add()).toBeNull()

  fireEvent.click(chooser().getByRole('button', { name: 'New batch' }))
  await settle()
  expect(screen.getByRole('dialog', { name: 'New batch' })).toBeInTheDocument()
  expect(screen.getByRole('checkbox', { name: /#7/ })).toBeChecked()
  expect(patches(calls)).toHaveLength(0)
})

test('a batch that changed meanwhile is refused, read again and said, never sent again; Add then sends from its new version and keeps the other edit', async () => {
  const world: Shelf = { task: free, drafts: [shelved(3, 'Image attachments', [5, 9])] }
  world.write = () => {
    // Another hand adds task 11 between the read and the write.
    world.drafts = [shelved(3, 'Image attachments', [5, 9, 11], 5)]
    world.write = undefined
    return json({ error: 'the batch has changed since it was read' }, 409)
  }
  const calls = serveShelf(world)
  await show()
  await openChooser()
  fireEvent.click(radio('Image attachments'))
  fireEvent.click(add()!)
  await settle()
  expect(patches(calls).map((c) => c.body)).toEqual([{ version: 4, tasks: [5, 9, 7] }])
  expect(chooser().getByRole('status')).toHaveTextContent(/Image attachments changed meanwhile/)
  expect(radio('Image attachments')).toBeChecked()
  expect(radio('Image attachments').closest('label')).toHaveTextContent(/3 tasks\D+4/)
  expect(bar()).toBeNull()

  fireEvent.click(add()!)
  await settle()
  expect(patches(calls).map((c) => c.body)).toEqual([{ version: 4, tasks: [5, 9, 7] }, { version: 5, tasks: [5, 9, 11, 7] }])
  expect(bar()).toHaveTextContent(/4\D+4/)
})

test('a task that changes while the chooser is open is read again and explained, and offers no Add', async () => {
  const world: Shelf = { task: free, drafts: [shelved(3, 'Image attachments', [5, 9])] }
  const calls = serveShelf(world)
  await show()
  await openChooser()
  fireEvent.click(radio('Image attachments'))
  world.task = { ...free, status: 'queued' }
  await event(1, 7)
  expect(chooser().getByText(/changed meanwhile and cannot join a batch now/)).toHaveTextContent(/queued/)
  expect(chooser().queryAllByRole('radio')).toHaveLength(0)
  expect(add()).toBeNull()
  expect(patches(calls)).toHaveLength(0)
})

test('a picked batch that starts while the chooser is open is said to be gone, and nothing is sent', async () => {
  const world: Shelf = { task: free, drafts: [shelved(3, 'Image attachments', [5, 9])] }
  const calls = serveShelf(world)
  await show()
  await openChooser()
  fireEvent.click(radio('Image attachments'))
  world.drafts = []
  await event(1, 5)
  expect(chooser().getByRole('status')).toHaveTextContent(/Image attachments changed meanwhile and can no longer take it/)
  expect(add()).toBeNull()
  expect(patches(calls)).toHaveLength(0)
})

test.each([
  ['the server refuses it', false, true],
  ['the task gained a dependency meanwhile', true, false],
])('an add refused with 400 because %s reads again, says why once and is not sent again', async (_, changed, alert) => {
  const world: Shelf = { task: free, drafts: [shelved(3, 'Image attachments', [5, 9])] }
  world.write = () => {
    if (changed) world.task = { ...free, dependencies: [{ id: 3, status: 'done' }] }
    return json({ error: 'task 7 depends on other tasks, and a task of a batch runs in the batch\'s order' }, 400)
  }
  const calls = serveShelf(world)
  await show()
  await openChooser()
  fireEvent.click(radio('Image attachments'))
  fireEvent.click(add()!)
  await settle()
  expect(patches(calls)).toHaveLength(1)
  expect(chooser().queryByRole('alert') !== null).toBe(alert)
  expect(chooser().queryByText(/changed meanwhile and cannot join a batch now/) !== null).toBe(changed)
  expect(bar()).toBeNull()
})

test('a read that comes back while a later one is out is shown, and one older than what is shown is not', async () => {
  const lists: ((drafts: Batch[]) => void)[] = []
  serve(free, (c) =>
    c.method === 'GET' && c.path === draftsPath ? new Promise<Response>((resolve) => lists.push((drafts) => resolve(json({ batches: drafts })))) : undefined,
  )
  await show()
  await openChooser()
  // Events of other tasks keep reads going, each sent before the one before it comes back.
  await event(1, 99)
  expect(lists).toHaveLength(2)
  await act(async () => lists[0]([shelved(3, 'Image attachments', [5, 9])]))
  await settle()
  expect(radio('Image attachments')).toBeInTheDocument()

  await event(2, 99)
  expect(lists).toHaveLength(3)
  await act(async () => lists[2]([shelved(3, 'Photo attachments', [5, 9], 5)]))
  await settle()
  expect(radio('Photo attachments')).toBeInTheDocument()
  await act(async () => lists[1]([shelved(3, 'Old attachments', [5], 3)]))
  await settle()
  expect(radio('Photo attachments')).toBeInTheDocument()
  expect(chooser().queryByText('Old attachments')).toBeNull()
})

test("an older read that succeeds after a newer one failed shows its batches, and the newer one's error stays until a later read succeeds", async () => {
  const lists: ((r: Response) => void)[] = []
  serve(free, (c) => (c.method === 'GET' && c.path === draftsPath ? new Promise<Response>((resolve) => lists.push(resolve)) : undefined))
  await show()
  await openChooser()
  await event(1, 99)
  expect(lists).toHaveLength(2)
  await act(async () => lists[1](json({ error: 'the server is restarting' }, 503)))
  await settle()
  expect(chooser().getByRole('alert')).toHaveTextContent('the server is restarting')
  await act(async () => lists[0](json({ batches: [shelved(3, 'Image attachments', [5, 9])] })))
  await settle()
  expect(radio('Image attachments')).toBeInTheDocument()
  expect(chooser().getByRole('alert')).toHaveTextContent('the server is restarting')

  await event(2, 99)
  expect(lists).toHaveLength(3)
  await act(async () => lists[2](json({ batches: [shelved(3, 'Image attachments', [5, 9])] })))
  await settle()
  expect(chooser().queryByRole('alert')).toBeNull()
  expect(radio('Image attachments')).toBeInTheDocument()
})

test.each([
  ['renamed', () => shelved(3, 'Photo attachments', [5, 9], 5), /^Image attachments changed meanwhile, and is now named Photo attachments\./],
  ['reordered', () => shelved(3, 'Image attachments', [9, 5], 5), /^Image attachments changed meanwhile\./],
])('a picked batch %s elsewhere, with no task event, is read again and said, and Add sends from its new version', async (_, next, said) => {
  const world: Shelf = { task: free, drafts: [shelved(3, 'Image attachments', [5, 9])] }
  const calls = serveShelf(world)
  await show()
  await openChooser()
  fireEvent.click(radio('Image attachments'))
  world.drafts = [next()]
  await act(() => vi.advanceTimersByTimeAsync(refreshMs))
  await settle()
  expect(chooser().getByRole('status')).toHaveTextContent(said)
  expect(chooser().getByRole('radio', { checked: true })).toHaveAccessibleName(new RegExp(next().name))

  fireEvent.click(add()!)
  await settle()
  expect(patches(calls).map((c) => c.body)).toEqual([{ version: 5, tasks: [...next().task_ids, 7] }])
})

test('the chooser opened from the keyboard keeps Tab inside it, so the page behind cannot be started, and Escape gives the focus back', async () => {
  const calls = serveShelf({ task: free, drafts: [shelved(3, 'Image attachments', [5, 9]), shelved(4, 'Release notes', [11])] })
  // Testing Library's wrapper of user-event waits on a timer it advances only under Jest's fake timers.
  vi.useFakeTimers({ shouldAdvanceTime: true })
  render(
    <MemoryRouter initialEntries={['/tasks/7']}>
      <App />
    </MemoryRouter>,
  )
  await settle()
  const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime })
  const opener = button('Add to batch')!
  opener.focus()
  await user.keyboard('{Enter}')
  await settle()
  const dialog = screen.getByRole('dialog')
  const inside = () => expect(dialog).toContainElement(document.activeElement as HTMLElement)
  inside()
  // The keys that, with the focus left on the opener, reached Start and started the draft.
  await user.tab()
  inside()
  await user.keyboard('{Enter}')
  for (const shift of [false, false, false, false, false, true, true, true, true, true]) {
    await user.tab({ shift })
    inside()
  }
  expect(calls.filter((c) => c.method === 'POST')).toHaveLength(0)

  await user.keyboard('{Escape}')
  expect(screen.queryByRole('dialog')).toBeNull()
  expect(document.activeElement).toBe(button('Add to batch'))
})

const issue = (screen: NonNullable<Task['issue']>['screen']): Task['issue'] => ({
  number: 212, url: 'https://github.com/acme/web/issues/212', screen, screening: false, trigger: 'A raw IP address.', failures: 0, failure: '',
})
const imported: Task = { ...draft, dependencies: [], requester: 'github' }

test("an imported issue links to GitHub, and its draft offers Start only once the issue passed its screen or was approved", async () => {
  for (const [state, buttons] of [
    ['screening', ['Cancel task']],
    ['flagged', ['Cancel task']],
    ['passed', ['Edit', 'Add to batch', 'Start', 'Cancel task']],
    ['approved', ['Edit', 'Add to batch', 'Start', 'Cancel task']],
  ] as const) {
    serve({ ...imported, issue: issue(state) })
    await show()
    expect(screen.getByRole('link', { name: /Issue 212/ })).toHaveAttribute('href', 'https://github.com/acme/web/issues/212')
    expect(screen.getByRole('img', { name: 'GitHub issue' })).toBeInTheDocument()
    expect(headButtons(), state).toEqual(buttons)
    // The images the screen reads take no other while the issue is held.
    expect(screen.queryByRole('button', { name: /Attach an image/ }) === null, state).toBe(state === 'screening' || state === 'flagged')
    cleanup()
  }
})

test('an issue dismissal keeps the same focused dialog across layout changes', async () => {
  const media = Object.assign(new EventTarget(), { matches: false })
  vi.stubGlobal('matchMedia', () => media)
  const flagged: Task = { ...imported, needs_you: true, needs: 'flagged', issue: issue('flagged') }
  const calls = serve(flagged, (c) => c.method === 'POST' ? json({ ...cancelled, issue: issue('dismissed') }) : undefined)
  await show()
  const dismiss = screen.getByRole('button', { name: 'Dismiss' })
  const posts = () => calls.filter((c) => c.method === 'POST')

  for (const phone of [true, false]) {
    dismiss.focus()
    fireEvent.click(dismiss)
    const dialog = screen.getByRole('dialog')
    const [keep, confirm] = within(dialog).getAllByRole('button')
    keep.focus()
    act(() => {
      media.matches = phone
      media.dispatchEvent(new Event('change'))
    })
    expect(screen.queryByRole('complementary') === null).toBe(phone)
    expect(screen.getByRole('dialog')).toBe(dialog)
    expect(keep).toHaveFocus()
    expect(posts()).toHaveLength(0)

    if (phone) {
      fireEvent.keyDown(keep, { key: 'Escape' })
      expect(dismiss).toHaveFocus()
    } else {
      fireEvent.click(confirm)
      await settle()
    }
    expect(screen.queryByRole('dialog')).toBeNull()
  }
  expect(posts().map((c) => c.body)).toEqual([{ action: 'dismiss' }])
})

test('an unpriced session shows token counts without a zero dollar estimate', async () => {
  serve({ ...base, cost_unavailable: true, cost_estimate_usd: 0, cost_missing_sessions: 1,
    agent: { harness: 'codex', model: 'work-v2', effort: 'high', model_review: 'review-v3', model_strong: 'strong-v4' },
    usage: [{ source: 'subscription', model: 'gpt', input: 714, output: 22, cache_read: 305, cache_write: 0, cost_estimate_usd: 0 }] })
  await show()
  expect(document.body).not.toHaveTextContent('$0.00')
  expect(screen.getAllByRole('row')[1]).toHaveTextContent('714')
  for (const value of ['work-v2', 'high', 'review-v3', 'strong-v4']) expect(document.body).toHaveTextContent(value)
})

test('a later hold from a peer supersedes a previous local check', async () => {
  const local = '2030-01-02T08:00:00Z'
  const peer = '2030-01-02T09:30:00Z'
  serve({ ...base, waiting: 'peer-marker', waiting_until: peer,
    stop: { reason: 'usage_limit', explanation: '', action: 'none', resets_at: null, next_check: local } })
  await show()
  const line = screen.getByText('peer-marker', { exact: false })
  expect(line).toHaveTextContent(clock(peer))
  expect(line).not.toHaveTextContent(clock(local))
})
