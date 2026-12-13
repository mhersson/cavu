import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { Link, useNavigationType, useSearchParams } from 'react-router'
import { api, ApiError, getBatch } from '../../api/client.ts'
import { useStream } from '../../api/stream.ts'
import type { Batch, BatchRow, Needs, Project, Row, Status, StopReason } from '../../api/types.ts'
import AddToBatch from '../../components/AddToBatch.tsx'
import { joinedLine, taskFact, whyNot } from '../../components/batch.ts'
import { count, finishedLimit, readLists } from '../../components/lists.ts'
import { NewBatchDialog } from '../../components/NewBatchDialog.tsx'
import { NewTaskDialog } from '../../components/NewTaskDialog.tsx'
import PageHead from '../../components/PageHead.tsx'
import StatusMark, { Marks } from '../../components/StatusMark.tsx'
import { clock } from '../../components/time.ts'
import { useNarrow } from '../../components/useNarrow.ts'
import { AddIcon, GitHubIcon, ListIcon, XIcon } from '../../components/icons.tsx'
import BoardIcon from './BoardIcon.tsx'
import './Board.css'

const statuses: Status[] = ['running', 'queued', 'blocked', 'in_review', 'draft', 'done', 'cancelled']
const actions: Record<Needs, string> = {
  '': 'Needs you',
  answer: 'Answer a question',
  retry: 'Retry the task',
  review: 'Review the pull request',
  take: 'Take the change',
  flagged: 'Approve or dismiss the issue',
  screen: 'Retry the screen',
}

export default function Board({ title = 'Board' }: { title?: 'Board' | 'Status' }) {
  const narrow = useNarrow()
  const [params, setParams] = useSearchParams()
  const intended = useRef(params)
  const navigation = useNavigationType()
  const [projects, setProjects] = useState<Project[]>([])
  const [creating, setCreating] = useState<'' | 'task' | 'batch'>('')
  // The draft a new batch is offered for, when its row's Add to batch found no batch to take it.
  const [seed, setSeed] = useState<Row | null>(null)
  const newBatch = (r: Row | null) => {
    setSeed(r)
    setCreating('batch')
  }
  const input = useRef<HTMLInputElement>(null)
  const finished = params.get('finished') === '1'
  const project = params.get('project') ?? ''
  const search = params.get('q') ?? ''

  useLayoutEffect(() => {
    intended.current = params
  }, [params])

  // While typing, the field can be ahead of the router. Other navigations restore the search from the address.
  useEffect(() => {
    const field = input.current
    if (field && (navigation !== 'REPLACE' || document.activeElement !== field)) field.value = search
  }, [navigation, search])

  useEffect(() => {
    api<{ projects: Project[] }>('GET', '/projects')
      .then((r) => setProjects(r.projects))
      .catch(() => {})
  }, [])

  // Several controls can change before the router commits the first navigation.
  const change = (values: Partial<Record<'q' | 'finished' | 'project', string>>, replace = false) => {
    const next = new URLSearchParams(intended.current)
    for (const [key, value] of Object.entries(values)) {
      if (value) next.set(key, value)
      else next.delete(key)
    }
    intended.current = next
    setParams(next, { replace })
  }
  const toggleFinished = () => change({ finished: intended.current.get('finished') === '1' ? '' : '1' })
  const resetInput = () => {
    if (input.current) {
      input.current.value = ''
      input.current.focus()
    }
  }
  const clearSearch = () => {
    change({ q: '' }, true)
    resetInput()
  }
  const clearFilters = () => {
    change({ q: '', project: '', finished: '' })
    resetInput()
  }

  const picker = (
    <label className="board-control project-picker">
      <BoardIcon name="project" />
      <span aria-hidden="true">{project || 'All projects'}</span>
      <BoardIcon name="chevron" />
      <select aria-label="Project" value={project} onChange={(e) => change({ project: e.target.value })}>
        <option value="">All projects</option>
        {project && !projects.some((p) => p.name === project) && <option>{project}</option>}
        {projects.map((p) => <option key={p.id}>{p.name}</option>)}
      </select>
    </label>
  )

  return (
    <div className="page board-page">
      <PageHead group="Workspace" title={title}>
        {narrow ? picker : (
          <>
            <button className="btn" onClick={() => newBatch(null)}>New batch</button>
            <button className="btn primary" onClick={() => setCreating('task')}>New task</button>
          </>
        )}
      </PageHead>
      <div className="board-filters">
        <div className="board-control board-search">
          <BoardIcon name="search" />
          <input
            ref={input}
            type="search"
            aria-label="Search by title or task ID"
            placeholder="Search by title or #ID"
            enterKeyHint="search"
            defaultValue={search}
            onChange={(e) => change({ q: e.target.value }, true)}
            onKeyDown={(e) => { if (e.key === 'Escape' && e.currentTarget.value) clearSearch() }}
          />
          {search && (
            <button type="button" aria-label="Clear search" onClick={clearSearch}><XIcon /></button>
          )}
        </div>
        {!narrow && (
          <>
            {picker}
            <label className="board-checkbox">
              <input type="checkbox" checked={finished} onChange={toggleFinished} /> Done and cancelled
            </label>
          </>
        )}
      </div>
      {narrow && (
        <button className="board-finished" aria-pressed={finished} aria-controls="board-list" onClick={toggleFinished}>
          <BoardIcon name="done" />Done and cancelled
        </button>
      )}
      <Groups key={`${finished}/${project}`} project={project} finished={finished} search={search} clearFilters={clearFilters} newBatch={newBatch} />
      {creating === 'task' && <NewTaskDialog onClose={() => setCreating('')} />}
      {creating === 'batch' && (
        <NewBatchDialog project={seed?.project ?? project} task={seed?.id} onClose={() => setCreating('')} onNewTask={() => setCreating('task')} />
      )}
    </div>
  )
}

const normalize = (s: string) => s.toLowerCase().replaceAll('’', "'")

// What a row that needs a person asks of them.
function action(needs: Needs, stop: StopReason | '') {
  if (needs !== 'retry' || !stop) return actions[needs]
  if (stop === 'ci_failed') return 'Retry after failed CI'
  if (stop === 'verify_failed') return 'Retry after failed verification'
  return `${actions.retry} (${stop.replaceAll('_', ' ')})`
}

// An opened batch's view as last read, and the line of a read that failed after it.
type View = { read: number; batch?: Batch; error?: string }

function Groups({ project, finished, search, clearFilters, newBatch }: {
  project: string
  finished: boolean
  search: string
  clearFilters: () => void
  newBatch: (r: Row) => void
}) {
  const [{ rows, batches, error }, setResult] = useState<{ read: number; rows: Row[] | null; batches: BatchRow[]; error: string }>({
    read: 0, rows: null, batches: [], error: '',
  })
  const [opened, setOpened] = useState<number[]>([])
  const [views, setViews] = useState<Record<number, View>>({})
  const [adding, setAdding] = useState<Row | null>(null)
  const [joined, setJoined] = useState<{ batch: Batch; task: number } | null>(null)
  const sequence = useRef(0)

  const readView = (id: number) => {
    const read = ++sequence.current
    const apply = (v: View) => setViews((vs) => (vs[id]?.read ?? 0) > read ? vs : { ...vs, [id]: { batch: vs[id]?.batch, ...v } })
    getBatch(id).then((batch) => apply({ read, batch }), (e: unknown) => apply({ read, error: e instanceof Error ? e.message : String(e) }))
  }
  const toggle = (id: number) => {
    if (opened.includes(id)) return setOpened(opened.filter((x) => x !== id))
    setOpened([...opened, id])
    readView(id)
  }

  const reload = () => {
    const read = ++sequence.current
    // A slower read may still be the freshest result available while its successor is in flight.
    const apply = (lists: { tasks: Row[]; batches: BatchRow[] } | null, message = '') => {
      setResult((current) => read > current.read ? { read, rows: lists?.tasks ?? null, batches: lists?.batches ?? [], error: message } : current)
    }
    readLists(finished, project)
      .then((lists) => apply(lists))
      .catch((e: unknown) => {
        if (project && e instanceof ApiError && e.status === 400) apply(null, e.message)
      })
    opened.filter((id) => batches.some((b) => b.id === id)).forEach(readView)
  }
  useStream(reload)

  // The batch opens in place with the task at its end, as the write answered it.
  const added = (b: Batch, task: number) => {
    setAdding(null)
    setJoined({ batch: b, task })
    const read = ++sequence.current
    setViews((vs) => ({ ...vs, [b.id]: { read, batch: b } }))
    setOpened((ids) => (ids.includes(b.id) ? ids : [...ids, b.id]))
    reload()
  }

  const query = normalize(search.trim())
  const exactId = /^#\d+$/.test(query)
  const shown = (rows ?? []).filter((r) => {
    if (!query) return true
    if (exactId) return query === '#' + r.id
    return query === String(r.id) || normalize(r.title).includes(query)
  })
  // A task's number finds the batch that holds it; a batch has no number of its own to search for.
  const holds = (b: BatchRow) => b.task_ids.some((id) => (exactId ? '#' + id : String(id)) === query)
  const shownBatches = batches.filter((b) => !query || holds(b) || (!exactId && normalize(b.name).includes(query)))
  const n = shown.length
  const m = shownBatches.length
  const unit = query
    ? `${n + m} ${n + m === 1 ? 'match' : 'matches'}`
    : `${n} ${finished ? '' : 'open '}${n === 1 ? 'task' : 'tasks'}` + (m ? ` and ${m} ${m === 1 ? 'batch' : 'batches'}` : '')
  const projects = new Set([...shown, ...shownBatches].map((r) => r.project)).size
  const scope = project ? ' in ' + project : projects ? ` across ${projects} ${projects === 1 ? 'project' : 'projects'}` : ''
  const limitedHistory = finished && query && ['done', 'cancelled'].some(
    (status) => rows?.filter((r) => r.status === status).length === finishedLimit,
  )

  return (
    <>
      <p className="sub board-count" role="status" data-error={!!error} aria-busy={!rows && !error}>
        {rows ? <>{unit}<span>{scope}</span></> : error || 'Loading tasks…'}
      </p>
      <div id="board-list">
        {joined && (
          <p className="board-note" role="status">
            {joinedLine(joined.batch, joined.task)} <Link to={`/batches/${joined.batch.id}`}>Open the batch</Link>
          </p>
        )}
        {limitedHistory && <p className="board-limit" role="note">Finished history is limited to the newest {finishedLimit} done and {finishedLimit} cancelled tasks.</p>}
        {(error || (rows && !n && !m)) && (
          <div className="board-empty">
            {!error && <strong>{query || project ? 'No matching tasks' : finished ? 'No tasks yet' : 'No open tasks'}</strong>}
            {(query || project) && <button className="btn" onClick={clearFilters}>Clear filters</button>}
          </div>
        )}
        {statuses.map((status) => {
          const group = shown.filter((r) => r.status === status)
          const groupBatches = shownBatches.filter((b) => b.status === status)
          return (group.length > 0 || groupBatches.length > 0) && (
            <TaskGroup key={status + '/' + query} status={status} count={count(status, group.length, groupBatches.length)}>
              {groupBatches.map((b) => (
                <BatchItem key={b.id} batch={b} showProject={!project} open={opened.includes(b.id)} view={views[b.id]} toggle={() => toggle(b.id)} />
              ))}
              {group.map((r) => (
                <TaskRow key={r.id} row={r} showProject={!project} onAdd={whyNot(r, r.depends_on.length) ? undefined : () => setAdding(r)} />
              ))}
            </TaskGroup>
          )
        })}
      </div>
      {adding && (
        <AddToBatch
          task={adding.id}
          project={adding.project}
          onClose={() => setAdding(null)}
          onAdded={(b) => added(b, adding.id)}
          onNewBatch={() => {
            setAdding(null)
            newBatch(adding)
          }}
        />
      )}
    </>
  )
}

function TaskGroup({ status, count, children }: { status: Status; count: number | string; children: ReactNode }) {
  const [collapsed, setCollapsed] = useState(false)
  return (
    <section className="board-group" aria-label={status}>
      <h2>
        <button aria-expanded={!collapsed} aria-controls={'rows-' + status} onClick={() => setCollapsed(!collapsed)}>
          <StatusMark status={status}><BoardIcon name={status} /></StatusMark>
          <span className="group-count">{count}</span>
          <BoardIcon name="chevron" />
        </button>
      </h2>
      <div id={'rows-' + status} hidden={collapsed}>
        {children}
      </div>
    </section>
  )
}

// A draft's row holds a button, which a link may not: there the title's link covers the row instead.
function TaskRow({ row: r, showProject, onAdd }: { row: Row; showProject: boolean; onAdd?: () => void }) {
  const name = (
    <>
      {r.issue && <GitHubIcon label={`From GitHub issue ${r.issue.number}`} />}
      {r.title}
    </>
  )
  const title = onAdd ? <Link className="row-title" to={`/tasks/${r.id}`}>{name}</Link> : <span className="row-title">{name}</span>
  const cells = (
    <>
      <span className="row-id">#{r.id}</span>
      {title}
      {showProject && <span className="row-project"><BoardIcon name="project" />{r.project}</span>}
      {(r.needs_you || r.waiting || r.waiting_until || onAdd) && (
        <span className="row-notes">
          {r.needs_you && (
            <span className="row-action"><BoardIcon name="person" />{action(r.needs, r.stop_reason)}</span>
          )}
          {(r.waiting || r.waiting_until) && (
            <span className="row-wait"><BoardIcon name="queued" />
              <span>{r.waiting}{r.waiting_until && ` Until ${clock(r.waiting_until)}.`}</span>
            </span>
          )}
          {onAdd && (
            <button className="btn link row-add" aria-label={`Add to batch: task ${r.id}`} onClick={onAdd}>
              <AddIcon />
              Add to batch
            </button>
          )}
        </span>
      )}
      <BoardIcon name="chevron" />
    </>
  )
  return onAdd ? <div className="board-row draft-row">{cells}</div> : <Link className="board-row" to={`/tasks/${r.id}`}>{cells}</Link>
}

// A batch as one row, which opens in place to its tasks in order.
function BatchItem({ batch: b, showProject, open, view, toggle }: {
  batch: BatchRow
  showProject: boolean
  open: boolean
  view?: View
  toggle: () => void
}) {
  let needs = action(b.needs, b.stop_reason)
  // A batch's pull request is the whole batch's to review, so only a stop names its task.
  if (b.needs !== 'review' && b.needs_position) needs = `Task ${b.needs_position}: ${needs[0].toLowerCase()}${needs.slice(1)}`
  const v = view?.batch
  const current = v?.started_at && !v.complete && v.status !== 'cancelled' ? v.tasks.findIndex((t) => t.mark !== 'verified') : -1
  return (
    <>
      <div className="board-row batch-row">
        <span className="row-id"><ListIcon /></span>
        <Link className="row-title" to={`/batches/${b.id}`}>{b.name}</Link>
        {showProject && <span className="row-project"><BoardIcon name="project" />{b.project}</span>}
        <span className="row-notes">
          <span className="batch-progress">
            <Marks marks={b.marks} />
            <span>{b.status === 'draft' ? `${b.size} ${b.size === 1 ? 'task' : 'tasks'}, not started` : `${b.verified} of ${b.size} verified`}</span>
            <StatusMark status={b.status} />
          </span>
          {b.needs_you && <span className="row-action"><BoardIcon name="person" />{needs}</span>}
          {b.waiting && <span className="row-wait"><BoardIcon name="queued" /><span>{b.waiting}</span></span>}
        </span>
        <button className="batch-toggle" aria-expanded={open} aria-controls={`batch-${b.id}`} aria-label={`Tasks of ${b.name}`} onClick={toggle}>
          <BoardIcon name="chevron" />
        </button>
      </div>
      <ol className="batch-tasks" id={`batch-${b.id}`} hidden={!open}>
        {view?.error && <li className="batch-error">{view.error}</li>}
        {v?.tasks.map((t, i) => (
          <li key={t.id}>
            <Link to={`/tasks/${t.id}`} aria-current={i === current ? 'step' : undefined}>
              <span className="pos">{i + 1}</span>
              <StatusMark status={t.mark} />
              <span className="title">{t.title}</span>
              <span className={'fact' + (t.needs_you ? ' act' : '')}>{taskFact(t)}</span>
            </Link>
          </li>
        ))}
      </ol>
    </>
  )
}
