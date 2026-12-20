import { NeedIcon } from '../../components/NeedIcon.tsx'
import { useEffect, useRef, useState } from 'react'
import { Link } from 'react-router'
import { api, listBatches } from '../../api/client.ts'
import { useStream } from '../../api/stream.ts'
import type { BatchRow, Needs, Row, Status, Task } from '../../api/types.ts'
import { AddIcon, GitHubIcon, ListIcon } from '../../components/icons.tsx'
import NeedsBox from '../../components/NeedsBox.tsx'
import { NewTaskDialog } from '../../components/NewTaskDialog.tsx'
import PageHead from '../../components/PageHead.tsx'
import StatusMark from '../../components/StatusMark.tsx'
import { ago, clock } from '../../components/time.ts'
import { useNarrow } from '../../components/useNarrow.ts'
import HarnessSwitch from './HarnessSwitch.tsx'
import './NeedsYou.css'

// The tasks of batches work as their batches: a batch is one line of its own.
type Lists = { needing: Row[]; working: Row[]; batches: BatchRow[] }

const open: Status[] = ['queued', 'running', 'blocked', 'in_review']

const kinds: Record<Needs, string> = {
  '': '',
  answer: 'Question',
  retry: 'Stopped',
  review: 'Ready for review',
  take: 'Change to take',
  flagged: 'Issue flagged',
  screen: 'Screen failed',
}

// A row that needs a person has the time it began to.
const since = (r: Row) => r.needs_you_since!
const kind = (r: Row) =>
  kinds[r.needs] + (r.needs === 'retry' ? ', ' + r.stop_reason.replace(/_/g, ' ') : '') + ', ' + ago(since(r))
// "2 tasks wait", "1 batch waits" or "2 tasks and 1 batch wait".
const some = (t: number, b: number, one: string, many: string) =>
  [(t || !b) && (t === 1 ? '1 task' : `${t} tasks`), b && (b === 1 ? '1 batch' : `${b} batches`)].filter(Boolean).join(' and ') +
  ' ' + (t + b === 1 ? one : many)
// The review of a complete batch is on its newest verified task and is the batch's one item.
const whole = (r: Row) => r.batch !== null && r.needs === 'review'

export default function NeedsYou() {
  const narrow = useNarrow()
  const [lists, setLists] = useState<Lists | null>(null)
  const [views, setViews] = useState(new Map<number, Task>())
  const [chosen, setChosen] = useState(0)
  const [creating, setCreating] = useState(false)
  // A refused task that needs nothing more stays in view with the refusal until the person moves on.
  const [held, setHeld] = useState(0)

  const needing = lists?.needing ?? []
  const working = lists?.working ?? []
  const batches = lists?.batches ?? []
  const listed = needing.map((r) => r.id)
  const boxes = held && !listed.includes(held) ? [held, ...listed] : listed
  const shown = narrow ? boxes : chosen ? [chosen] : []

  const keep = (t: Task) => setViews((m) => new Map(m).set(t.id, t))
  const read = (id: number) => {
    api<Task>('GET', `/tasks/${id}`)
      .then(keep)
      .catch(() => {}) // the next event or reconnect reads again
  }

  const readLists = () => {
    Promise.all([
      api<{ tasks: Row[] }>('GET', '/tasks?needs_you=true'),
      api<{ tasks: Row[] }>('GET', `/tasks?status=${open.join(',')}&batch=none`),
      listBatches(open),
    ])
      .then(([n, w, b]) => {
        const rows = n.tasks.toSorted((a, b) => Date.parse(since(b)) - Date.parse(since(a)))
        setLists({ needing: rows, working: w.tasks.filter((r) => !r.needs_you), batches: b.filter((x) => !x.needs_you) })
        // The choice holds while its task is listed, so a task that comes in does not take it away.
        setChosen((c) => ((held > 0 && c === held) || rows.some((r) => r.id === c) ? c : (rows[0]?.id ?? 0)))
      })
      .catch(() => {})
  }
  // A task that no longer needs a person leaves the list now, not at the next burst of events.
  const acted = (t: Task, refused = false) => {
    keep(t)
    setHeld(refused && !t.needs ? t.id : 0)
    if (!t.needs && !refused) readLists()
  }

  useStream((ids) => {
    readLists()
    for (const id of shown) if (!ids || ids.has(id)) read(id)
  })

  // A task is read as it comes into view, and after that when an event names it.
  const inView = useRef(new Set<number>())
  useEffect(() => {
    for (const id of shown) if (!inView.current.has(id)) read(id)
    inView.current = new Set(shown)
  })

  // How long ago is worked out as the page renders, so a quiet page renders each minute.
  const [, setMinute] = useState(0)
  useEffect(() => {
    const timer = setInterval(() => setMinute((m) => m + 1), 60000)
    return () => clearInterval(timer)
  }, [])

  const n = needing.length
  const wholes = needing.filter(whole).length
  const empty = lists !== null && n === 0 && !held
  const sub = n ? some(n - wholes, wholes, 'waits', 'wait') + ' for you' + (narrow ? '.' : ', the most recent first.') : lists ? null : 'Loading tasks…'
  const nobody = some(working.length, batches.length, 'is', 'are') + ' working without you.'
  const others = working.length + batches.length

  const header = (
    <PageHead group="Review queue" title="Needs you" summary={sub}>
      <HarnessSwitch />
      {!narrow && (
        <button className="btn primary" onClick={() => setCreating(true)}>
          <AddIcon /> New task
        </button>
      )}
    </PageHead>
  )

  if (narrow) {
    return (
      <div className="page needs-you">
        {header}
        {empty ? (
          <div className="empty">
            <b>Nothing needs you.</b>
            {nobody}
          </div>
        ) : (
          boxes.map((id) => {
            const t = views.get(id)
            return t && <NeedsBox key={id} task={t} onTask={acted} />
          })
        )}
      </div>
    )
  }

  const task = views.get(chosen)
  return (
    <div className="page needs-you">
      {header}
      {empty && (
        <>
          <div className="empty">
            <b>Nothing needs you.</b>
            {nobody} This page fills when a task needs you to answer it, retry it, review its pull request, take
            its change or decide on an imported issue.
          </div>
          {others > 0 && (
            <>
              <h2 className="sec">Working without you</h2>
              <p className="sub">{some(working.length, batches.length, 'that needs', 'that need')} nothing from you now.</p>
              <table className="rows">
                <tbody>
                  {batches.map((b) => (
                    <tr key={'b' + b.id}>
                      <td className="id">
                        <ListIcon />
                      </td>
                      <td className="proj">{b.project}</td>
                      <td>
                        <Link to={`/batches/${b.id}`}>{b.name}</Link>
                      </td>
                      <td>
                        <StatusMark status={b.status} />
                      </td>
                      <td className="wait">
                        {b.verified} of {b.size} verified
                      </td>
                      <td className="until" />
                    </tr>
                  ))}
                  {working.map((r) => (
                    <tr key={r.id}>
                      <td className="id">{r.id}</td>
                      <td className="proj">{r.project}</td>
                      <td>
                        <Link to={`/tasks/${r.id}`}>{r.title}</Link>
                      </td>
                      <td>
                        <StatusMark status={r.status} />
                      </td>
                      <td className="wait">{r.waiting}</td>
                      <td className="until">{r.waiting_until && `until ${clock(r.waiting_until)}`}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </>
          )}
        </>
      )}
      {(n > 0 || held > 0) && (
        <div className="panes">
          <div className="plist">
            {needing.map((r) => (
              <button
                key={r.id}
                className={`pitem k-${r.needs}`}
                aria-current={r.id === chosen || undefined}
                onClick={() => {
                  setChosen(r.id)
                  setHeld(0)
                }}
              >
                <NeedIcon kind={r.needs} />
                <span>
                  <span className="t1">
                    {r.issue && <GitHubIcon label={`From GitHub issue ${r.issue.number}`} />}
                    {r.batch && whole(r) ? r.batch.name : r.title}
                  </span>
                  <span className="t2">{kind(r)}</span>
                  {r.batch && (
                    <span className="t3">
                      <span className="chip">
                        <ListIcon />
                        {whole(r) ? `Batch of ${r.batch.size} ${r.batch.size === 1 ? 'task' : 'tasks'}` : r.batch.name}
                        {!whole(r) && (
                          <b>
                            {r.batch.position}/{r.batch.size}
                          </b>
                        )}
                      </span>
                    </span>
                  )}
                </span>
              </button>
            ))}
            {others > 0 && <h3>Working without you</h3>}
            {batches.map((b) => (
              <Link key={'b' + b.id} className="pitem" to={`/batches/${b.id}`}>
                <ListIcon />
                <span>
                  <span className="t1">{b.name}</span>
                  <span className="t2">
                    <StatusMark status={b.status} /> {b.verified} of {b.size} verified
                  </span>
                </span>
              </Link>
            ))}
            {working.map((r) => (
              <Link key={r.id} className="pitem" to={`/tasks/${r.id}`}>
                <span />
                <span>
                  <span className="t1">{r.title}</span>
                  <span className="t2">
                    <StatusMark status={r.status} /> {r.waiting}
                  </span>
                </span>
              </Link>
            ))}
          </div>
          <div className="detail">{task && <NeedsBox flat task={task} onTask={acted} key={task.id} />}</div>
        </div>
      )}
      {creating && <NewTaskDialog onClose={() => setCreating(false)} />}
    </div>
  )
}
