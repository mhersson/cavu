import { useEffect, useId, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { Link, useLocation, useNavigate, useParams } from 'react-router'
import { api, ApiError, editBatch, getBatch } from '../../api/client.ts'
import { useDrop, useUploads } from '../../api/images.ts'
import { useStream } from '../../api/stream.ts'
import type { Batch, BatchMark, Issue, TaskEvent, Task as TaskView } from '../../api/types.ts'
import { harnessName, role } from '../../components/agent.ts'
import AddToBatch from '../../components/AddToBatch.tsx'
import { held, holds, joinedLine, prState, whyNot } from '../../components/batch.ts'
import Dialog from '../../components/Dialog.tsx'
import { Estimate, EstimateSummary, MissingCost } from '../../components/Estimate.tsx'
import { ChangeFacts, PullRequestFacts, ReviewFacts } from '../../components/Facts.tsx'
import Field from '../../components/Field.tsx'
import { GitHubIcon, ListIcon, SymbolIcon } from '../../components/icons.tsx'
import Images, { DropBox } from '../../components/Images.tsx'
import { Markdown } from '../../components/Markdown.tsx'
import NeedsBox from '../../components/NeedsBox.tsx'
import { NewBatchDialog } from '../../components/NewBatchDialog.tsx'
import PageHead from '../../components/PageHead.tsx'
import StatusMark from '../../components/StatusMark.tsx'
import Timeline from '../../components/Timeline.tsx'
import { clock, duration } from '../../components/time.ts'
import { useNarrow } from '../../components/useNarrow.ts'
import './Task.css'

const usd = (n: number) => '$' + n.toFixed(2)
const message = (e: unknown) => (e instanceof Error ? e.message : String(e))
const either = (ways: string[]) => (ways.length > 1 ? ways.slice(0, -1).join(', ') + ' or ' + ways.at(-1) : ways[0])
const num = (n: number) => (n >= 1e6 ? (n / 1e6).toFixed(2) + ' M' : n >= 1e3 ? Math.round(n / 1e3) + ' k' : String(n))

export default function Task() {
  const { id } = useParams()
  // A link from one task to another remounts the page, so its first read is the new task's.
  return <Page key={id} id={Number(id)} />
}

function Meter({ label, now, max }: { label: string; now: number; max: number }) {
  return (
    <div className="meter" role="meter" aria-label={label} aria-valuemin={0} aria-valuenow={now} aria-valuemax={max}>
      <i style={{ width: `${Math.min(100, (100 * now) / max)}%` }} />
    </div>
  )
}

function Cost({ task }: { task: TaskView }) {
  const a = task.agent
  const work = a && role(a.model, a.effort)
  const review = a && role(a.model_review, a.effort_review)
  const strong = a && role(a.model_strong, a.effort_strong)
  return (
    <section>
      <h3><SymbolIcon name="spend" />Cost and use</h3>
      <dl className="kv">
        {a && (
          <>
            <dt>Agent</dt><dd>{harnessName(a)}</dd>
            <dt>{work === review && work === strong ? 'All roles' : 'Work'}</dt><dd>{work}</dd>
            {(review !== work || strong !== work) && (
              <>
                <dt>Review</dt><dd>{review}</dd>
                <dt>Strong</dt><dd>{strong}</dd>
              </>
            )}
          </>
        )}
        <Estimate view={task} />
        <dt>Time</dt>
        <dd>{duration(task.duration_ms)}</dd>
      </dl>
      <MissingCost view={task} />
      {task.usage.length > 0 && (
        <div className="usage-scroll">
          <table className="usage">
            <thead>
              <tr>
                <th>Model</th>
                <th>In</th>
                <th>Out</th>
                <th>Cache read</th>
                <th>Cache write</th>
              </tr>
            </thead>
            <tbody>
              {task.usage.map((u) => (
                <tr key={u.source + u.model}>
                  <td>{u.model.replace('claude-', '')}</td>
                  <td>{num(u.input)}</td>
                  <td>{num(u.output)}</td>
                  <td>{num(u.cache_read)}</td>
                  <td>{num(u.cache_write)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  )
}

function Budget({ task }: { task: TaskView }) {
  const b = task.budget
  return (
    <section>
      <h3><SymbolIcon name="turns" />Since you last acted</h3>
      <div className="small">
        {b.turns} of {b.max_turns} turns
      </div>
      <Meter label="Turns" now={b.turns} max={b.max_turns} />
      <div className="small">
        {b.minutes} of {b.max_minutes} minutes
      </div>
      <Meter label="Minutes" now={b.minutes} max={b.max_minutes} />
      {b.usd !== undefined && b.max_usd !== undefined && (
        <>
          <div className="small">
            {usd(b.usd)} of {usd(b.max_usd)}
          </div>
          <Meter label="Money" now={b.usd} max={b.max_usd} />
        </>
      )}
      {b.day_usd !== undefined && b.max_day_usd !== undefined && (
        <>
          <div className="small">
            {usd(b.day_usd)} of {usd(b.max_day_usd)} today
          </div>
          <Meter label="Money today" now={b.day_usd} max={b.max_day_usd} />
        </>
      )}
    </section>
  )
}

// Once a task has started, its run is what the page is for: a body longer than the fold shows its first lines until asked.
function Body({ text, folds }: { text: string; folds: boolean }) {
  const id = useId()
  const ref = useRef<HTMLDivElement>(null)
  const [whole, setWhole] = useState(false)
  const [cut, setCut] = useState(false)
  const fold = folds && !whole

  // Measured as rendered, so wrapped lines count, and again when a new width wraps them anew; a pixel is rounding.
  useLayoutEffect(() => {
    const el = ref.current
    if (!el || !fold) return
    const measure = () => setCut(el.scrollHeight > el.clientHeight + 1)
    measure()
    const watch = new ResizeObserver(measure)
    watch.observe(el)
    return () => watch.disconnect()
  }, [fold, text])

  return (
    <div className="task-body">
      <div id={id} ref={ref} className={fold ? (cut ? 'fold cut' : 'fold') : undefined}>
        <Markdown text={text} />
      </div>
      {folds && cut && (
        <button className="btn link" aria-expanded={whole} aria-controls={id} onClick={() => setWhole(!whole)}>
          {whole ? 'Show less' : 'Show the whole task'}
        </button>
      )}
    </div>
  )
}

type Editing = { was: TaskView; title: string; body: string; depends: string }

// Rows cannot see wrapped lines: grow the box to show all it holds, and never shrink it, so a drag taller stays.
function grow(el: HTMLTextAreaElement | null) {
  if (el && el.scrollHeight > el.clientHeight) el.style.height = `${el.offsetHeight + el.scrollHeight - el.clientHeight}px`
}

function Page({ id }: { id: number }) {
  const narrow = useNarrow()
  const navigate = useNavigate()
  // The new-task form hands over what it could not do once the task existed: images it could not attach, or the start.
  // Taken once: the history entry would hand it over again on Back, Forward or a reload.
  const location = useLocation()
  const handed = location.state as { images?: string; refused?: string } | null
  useEffect(() => {
    if (handed) navigate('.', { replace: true })
  }, [handed, navigate])
  const [task, updateTask] = useState<TaskView | null>(null)
  // A cleanup event can deliver the draft before the restore request returns its pending state.
  const setTask = (next: TaskView) =>
    updateTask((current) => (current?.last_event_id ?? 0) > (next.last_event_id ?? 0) ? current : next)
  const [missing, setMissing] = useState('')
  const [asking, setAsking] = useState(false)
  const [refused, setRefused] = useState(handed?.refused ?? '')
  const [edit, setEdit] = useState<Editing | null>(null)
  const [sending, setSending] = useState(false)
  const [events, setEvents] = useState<TaskEvent[]>([])
  const [stretches, setStretches] = useState<ReadonlySet<number>>(() => new Set())
  const asked = useRef(new Set<number>())
  // A task of a batch reads its batch for the order, the marks and what the pull request holds.
  const [batch, setBatch] = useState<Batch | null>(null)
  const batchRead = useRef(0)
  const [outOf, setOutOf] = useState<TaskView['batch']>(null)
  const [adding, setAdding] = useState<'' | 'pick' | 'new'>('')
  const [joined, setJoined] = useState<Batch | null>(null)
  // The pencil on a batch's page opens a draft here with Edit open.
  const editAsked = useRef(new URLSearchParams(location.search).get('edit') === '1')

  const begin = (t: TaskView) => {
    setRefused('')
    setEdit({ was: t, title: t.title, body: t.body, depends: t.dependencies.map((d) => d.id).join(', ') })
  }
  // Only the newest read is shown: a batch's marks change with no new version.
  const readBatch = (of: number) => {
    const n = ++batchRead.current
    getBatch(of).then((b) => n === batchRead.current && setBatch(b), () => {})
  }
  const read = () =>
    api<TaskView>('GET', `/tasks/${id}`).then(
      (t) => {
        setTask(t)
        setMissing('')
        if (t.batch) readBatch(t.batch.id)
        if (editAsked.current) {
          editAsked.current = false
          if (t.status === 'draft') begin(t)
          navigate('.', { replace: true })
        }
      },
      (e: Error) => setMissing(e.message), // only shown while there is no task
    )
  // At the page's level: paste and drop on the page and the section's own controls share it.
  const up = useUploads(id, read, handed?.images)
  // On a desktop a draft takes a file dropped on its page, or an image pasted anywhere but into a field's text.
  const drop = useDrop(!narrow && task?.status === 'draft' && !held(task.issue), up.send)

  // Reads on while a page comes back full and its last id is below end.
  async function walk(query: Record<string, string>, size: number, end = Infinity) {
    const q = new URLSearchParams(query)
    const got: TaskEvent[] = []
    for (;;) {
      const page = (await api<{ events: TaskEvent[] }>('GET', `/tasks/${id}/events?${q}`)).events
      got.push(...page)
      if (page.length < size || page[size - 1].id >= end) return got
      q.set('after', String(page[size - 1].id))
    }
  }

  // Reads may overlap: the list keeps each event once, in id order.
  const add = (more: TaskEvent[]) =>
    setEvents((list) => [...new Map([...list, ...more].map((e) => [e.id, e])).values()].sort((a, b) => a.id - b.id))

  useStream((ids) => {
    if (ids && !ids.has(id)) {
      // Another task of its batch moved on: the task's wait and pull request follow it, with no event of the task's own.
      if (task?.batch && batch?.task_ids.some((t) => ids.has(t))) void read()
      return
    }
    void read()
    // Events never change and ids only rise, so only those after the newest can be new.
    // A failed read is made good by the next burst or reconnect, which reads from the same newest.
    const newest = events.at(-1)?.id
    walk(newest === undefined ? { agent: 'false', limit: '1000' } : { after: String(newest), limit: '1000' }, 1000).then(add, () => {})
  })

  const stretch = (start: number, end = Infinity) => {
    if (asked.current.has(start)) return
    asked.current.add(start)
    walk({ after: String(start) }, 200, end).then(
      (got) => {
        add(got.filter((e) => e.id < end))
        setStretches((s) => new Set(s).add(start))
      },
      () => asked.current.delete(start), // asked again at its next opening
    )
  }
  const timeline = <Timeline events={events} read={stretches} onStretch={stretch} />

  if (!task) {
    return (
      <div className="page task-page">
        {missing ? <p role="alert" className="refused">{missing}</p> : <p className="mono" role="status">Loading task…</p>}
      </div>
    )
  }

  async function act(action: 'start' | 'cancel' | 'restore') {
    setAsking(false)
    setSending(true)
    try {
      setTask(await api<TaskView>('POST', `/tasks/${id}/actions`, { action }))
      setRefused('')
    } catch (e) {
      setRefused(e instanceof Error ? e.message : String(e))
      await read()
    } finally {
      setSending(false)
    }
  }

  const close = () => {
    setEdit(null)
    setRefused('')
  }

  // One edit of the batch's list without this task, with the version read; then the page is the task as it is.
  async function takeOut(from: Batch, place: NonNullable<TaskView['batch']>) {
    setSending(true)
    setRefused('')
    try {
      await editBatch(from, { tasks: from.task_ids.filter((t) => t !== id) })
      setOutOf(place)
    } catch (e) {
      setRefused(e instanceof ApiError && e.status === 409 ? 'The batch changed meanwhile, so the task was not taken out. This is the task as it is now.' : message(e))
    }
    await read()
    setSending(false)
  }

  // The fields keep what was typed while reads go on; what is sent is measured against the task when Edit was pressed.
  async function save(e: Editing) {
    const ids = (e.depends.match(/\d+/g) ?? []).map(Number)
    const change: { title?: string; body?: string; depends_on?: number[] } = {}
    if (e.title !== e.was.title) change.title = e.title
    if (e.body !== e.was.body) change.body = e.body
    if (String(ids) !== String(e.was.dependencies.map((d) => d.id))) change.depends_on = ids
    if (Object.keys(change).length === 0) return close()
    setSending(true)
    try {
      setTask(await api<TaskView>('PATCH', `/tasks/${id}`, change))
      close()
    } catch (err) {
      setRefused(err instanceof Error ? err.message : String(err))
    }
    setSending(false)
  }

  const draft = task.status === 'draft'
  // An imported issue that has not passed its screen and was not approved starts on no button, its box or wait saying
  // why, and keeps the title, body and images its screen reads.
  const startable = draft && !held(task.issue)
  const cancelled = task.status === 'cancelled'
  const restoring = task.restore === 'pending'
  const restoreLabel = restoring ? 'Restoring to draft…' : 'Restore to draft'
  // A task of a batch starts with it and is cancelled only through it: its batch decides what it may do alone.
  const place = task.batch
  const b = place && batch?.id === place.id && batch.task_ids.includes(task.id) ? batch : null
  const mark: BatchMark = b?.tasks.find((t) => t.id === task.id)?.mark ?? task.status
  const pos = b ? b.task_ids.indexOf(task.id) + 1 : (place?.position ?? 0)
  const size = b?.task_ids.length ?? place?.size ?? 0
  const step = (at: number, label: string) =>
    b && at >= 1 && at <= size ? <Link className="beside" to={`/tasks/${b.task_ids[at - 1]}`}>{label}</Link> : <span className="beside" />
  const ways = b ? [b.can.skip && 'skip it', b.can.finish && 'finish the batch here', b.can.cancel && 'cancel the batch'].filter((w) => w !== false) : []
  let said: ReactNode = null
  if (place && draft)
    said = `It has no Start of its own: it starts ${mark === 'waiting' ? 'in its turn, from the commit the task before it leaves,' : `with ${place.name},`} as task ${pos} of ${size}. Taken out of the batch, it is a plain draft again, with a Start of its own.`
  else if (place && mark === 'verified')
    said = b?.complete ? `Verified. ${place.name} is complete, and its pull request holds this task.` : `Verified. It rests while ${place.name} runs, and the batch's pull request holds it.`
  else if (place && mark !== 'done' && mark !== 'cancelled')
    said = (
      <>
        It cannot be cancelled on its own: <Link to={`/batches/${place.id}`}>its batch's page</Link>{' '}
        {ways.length ? `can ${either(ways)}` : 'has what else can be done'}.
      </>
    )
  const notIn = b && mark !== 'verified' && mark !== 'done' &&
    (mark === 'running' || mark === 'queued' ? `Task ${pos}'s change joins it once it is verified.` : mark === 'blocked' ? `Task ${pos} is not in it.` : `Task ${pos} is not in it yet.`)
  const prFacts = b && task.pull_request ? (
    <PullRequestFacts pr={task.pull_request} state={prState(task.pull_request, b.complete)} holds={holds(b.verified)}>
      {notIn && <p className="small">{notIn}</p>}
    </PullRequestFacts>
  ) : (
    <PullRequestFacts pr={task.pull_request} />
  )
  const wait = !task.needs_you && task.waiting && (
    <>
      {task.waiting}
      {task.waiting_until && (task.stop?.next_check === task.waiting_until ? ` Next check at ${clock(task.waiting_until)}.` : ` Until ${clock(task.waiting_until)}.`)}
    </>
  )
  const addButton = whyNot(task, task.dependencies.length) === '' && (
    <button className="btn" disabled={sending} onClick={() => setAdding('pick')}>
      Add to batch
    </button>
  )
  const takeOutButton = place && draft && b?.can.edit && (
    <button className="btn" disabled={sending} onClick={() => void takeOut(b, place)}>
      Take out of the batch
    </button>
  )
  // A cancelled task of an ended batch is restored alone, and the restore takes it out of the batch.
  const taskAction = (!place || cancelled) && task.status !== 'done' && (!cancelled || task.restore) && (
    <button className="btn danger" disabled={sending || restoring} onClick={() => cancelled ? void act('restore') : setAsking(true)}>
      {cancelled ? restoreLabel : 'Cancel task'}
    </button>
  )
  const editButton = (
    <button className="btn" onClick={() => begin(task)}>
      Edit
    </button>
  )
  // An image still uploading would be refused once the task is started, and one still being removed could reach the
  // agent, so Start waits for both.
  const startButton = (
    <button className="btn primary" disabled={sending || up.going.length + up.removing.length > 0} onClick={() => void act('start')}>
      Start
    </button>
  )
  const saveButton = edit && (
    <button className="btn primary" disabled={sending} onClick={() => void save(edit)}>
      Save
    </button>
  )
  const dropButton = (
    <button className="btn" onClick={close}>
      Cancel
    </button>
  )
  const set = (key: 'title' | 'body' | 'depends', value: string) => setEdit((e) => e && { ...e, [key]: value })
  const cost = <EstimateSummary view={task} />
  const fold = (title: string, has: unknown, facts: ReactNode) =>
    has ? (
      <details className="acc">
        <summary>{title}</summary>
        {facts}
      </details>
    ) : null

  const overview = (
    <>
      {/* A verified task of a batch is never reviewed or taken on its own: the batch's pull request is. */}
      {(!place || (task.needs !== 'review' && task.needs !== 'take')) && <NeedsBox task={task} onTask={(t) => setTask(t)} onPage />}
      {(wait || said) && (
        <p className="waitline">
          {wait}
          {wait && said && ' '}
          {said}
        </p>
      )}
      {edit ? (
        <div className="task-edit">
          <div className="field">
            <textarea
              aria-label="Details"
              ref={grow}
              rows={Math.max(narrow ? 8 : 12, edit.body.split('\n').length + 1)}
              value={edit.body}
              onChange={(e) => {
                set('body', e.target.value)
                grow(e.target)
              }}
            />
          </div>
          {!place && (
            <Field label="Depends on">
              <input placeholder="Task numbers, such as 42" value={edit.depends} onChange={(e) => set('depends', e.target.value)} />
            </Field>
          )}
        </div>
      ) : (
        task.body && <Body text={task.body} folds={!draft} />
      )}
      <Images task={task} up={up} onTask={setTask} />
    </>
  )

  return (
    <div className={drop.over ? 'page task-page dropping' : 'page task-page'} {...drop.handlers}>
      {drop.over && <DropBox what="this task" cap={up.cap} />}
      {edit ? (
        <div className="page-head page-heading">
          <span className="field title-field">
            <input aria-label="Title" value={edit.title} onChange={(e) => set('title', e.target.value)} />
          </span>
          {!narrow && (
            <>
              {dropButton}
              {saveButton}
            </>
          )}
        </div>
      ) : (
        <PageHead
          title={task.title}
          group={<><Link to="/">Needs you</Link> / {task.project} / Task #{task.id}</>}
          meta={
            <>
              <StatusMark status={mark} />
              {task.issue && <IssueMark issue={task.issue} />}
              {!narrow && !task.issue && <span><SymbolIcon name="clock" />{clock(task.created_at)} via {task.requester}</span>}
              <span><SymbolIcon name="turns" />{task.turns} turns</span>
              <span><SymbolIcon name="spend" />{cost}</span>
            </>
          }
        >
          {!narrow && (draft || taskAction) && (
            <>
              {startable && editButton}
              {addButton}
              {startable && !place && startButton}
              {takeOutButton}
              {taskAction}
            </>
          )}
        </PageHead>
      )}
      {refused && <p role="alert" className="refused">{refused}</p>}
      {joined && place?.id === joined.id && (
        <p role="status" className="note">
          {joinedLine(joined, task.id)}
        </p>
      )}
      {outOf && !place && (
        <p role="status" className="note">
          It is out of {outOf.name} and a plain draft again. <Link to={`/batches/${outOf.id}`}>Add it back</Link> from the batch's page.
        </p>
      )}
      {place && (
        <nav className="batch-bar" aria-label="Its batch">
          {step(pos - 1, `‹ Task ${pos - 1}`)}
          <Link className="here" to={`/batches/${place.id}`}>
            <ListIcon />
            <span>
              Task {pos} of {size} in {place.name}
            </span>
          </Link>
          {step(pos + 1, `Task ${pos + 1} ›`)}
        </nav>
      )}
      {/* A change of width must keep the overview mounted so open dialogs and draft answers keep their focus. */}
      <div className={narrow ? undefined : 'task-grid'}>
        <div>
          {overview}
          {narrow && (
            <>
              {fold('Pull request', task.pull_request, prFacts)}
              {fold('Change', task.change, <ChangeFacts change={task.change} />)}
              {fold('Review', task.review, <ReviewFacts review={task.review} />)}
              {fold('Cost and use', true, <Cost task={task} />)}
            </>
          )}
          <h2 className="sec"><SymbolIcon name="clock" />What happened</h2>
          {timeline}
          {narrow && (edit || draft || taskAction) && (
            <div className="foot-acts">
              {edit ? (
                <>
                  {saveButton}
                  {dropButton}
                </>
              ) : (
                <>
                  {startable && !place && startButton}
                  {startable && editButton}
                  {addButton}
                  {takeOutButton}
                  {taskAction}
                </>
              )}
            </div>
          )}
        </div>
        {!narrow && (
          <aside className="rail">
            {prFacts}
            <ChangeFacts change={task.change} />
            <ReviewFacts review={task.review} />
            <Cost task={task} />
            <Budget task={task} />
            {task.dependencies.length > 0 && (
              <section>
                <h3>Depends on</h3>
                {task.dependencies.map((d) => (
                  <div key={d.id}>
                    <Link to={`/tasks/${d.id}`}>Task {d.id}</Link> <StatusMark status={d.status} />
                  </div>
                ))}
              </section>
            )}
          </aside>
        )}
      </div>
      {adding === 'pick' && (
        <AddToBatch
          task={task.id}
          project={task.project}
          onClose={() => setAdding('')}
          onAdded={(joins) => {
            setAdding('')
            setJoined(joins)
            setOutOf(null)
            void read()
          }}
          onNewBatch={() => setAdding('new')}
        />
      )}
      {adding === 'new' && <NewBatchDialog project={task.project} task={task.id} onClose={() => setAdding('')} onNewTask={() => navigate('/new')} />}
      {asking && (
        <Dialog kind="warning" title="Cancel this task?" onClose={() => setAsking(false)}>
          <div className="acts">
            <button className="btn" onClick={() => setAsking(false)}>
              Keep the task
            </button>
            <button className="btn danger" onClick={() => void act('cancel')}>
              Cancel the task
            </button>
          </div>
        </Dialog>
      )}
    </div>
  )
}

const screens: Record<Issue['screen'], string> = {
  screening: 'not screened yet',
  passed: 'passed its screen',
  flagged: 'flagged by the screen',
  approved: 'approved after a flag',
  dismissed: 'dismissed',
}

// The issue a task came from, as a link, with where its screen stands.
function IssueMark({ issue }: { issue: Issue }) {
  return (
    <span className="issue-mark">
      <a href={issue.url} target="_blank" rel="noreferrer">
        <GitHubIcon label="GitHub issue" />
        Issue {issue.number}
      </a>
      , {issue.screening ? 'being screened' : screens[issue.screen]}
    </span>
  )
}
