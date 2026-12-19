import { Fragment, useRef, useState, type ReactNode } from 'react'
import { Link, useNavigate, useParams } from 'react-router'
import { actOnBatch, api, ApiError, editBatch, getBatch } from '../../api/client.ts'
import { useStream } from '../../api/stream.ts'
import type { Batch as BatchView, Task } from '../../api/types.ts'
import { harnessName, role } from '../../components/agent.ts'
import Dialog from '../../components/Dialog.tsx'
import { Estimate, EstimateSummary, MissingCost } from '../../components/Estimate.tsx'
import { DraftPicker, NoDrafts } from '../../components/Drafts.tsx'
import { cap, holds as holdsOf, prState as state, tasks } from '../../components/batch.ts'
import { PullRequestFacts } from '../../components/Facts.tsx'
import { AddIcon } from '../../components/icons.tsx'
import { useFreeDrafts } from '../../components/lists.ts'
import NeedsBox from '../../components/NeedsBox.tsx'
import PageHead from '../../components/PageHead.tsx'
import StatusMark from '../../components/StatusMark.tsx'
import { duration } from '../../components/time.ts'
import { useNarrow } from '../../components/useNarrow.ts'
import Order from './Order.tsx'
import '../Task/Task.css'
import './Batch.css'

const message = (e: unknown) => (e instanceof Error ? e.message : String(e))
const changed = 'The batch changed meanwhile, so that was not done. This is the batch as it is now.'

type Asking = 'skip' | 'finish' | 'cancel' | 'delete' | 'add'

export default function Batch() {
  const { id } = useParams()
  return <Page key={id} id={Number(id)} />
}

function Page({ id }: { id: number }) {
  const narrow = useNarrow()
  const navigate = useNavigate()
  const [batch, setBatch] = useState<BatchView | null>(null)
  const [missing, setMissing] = useState('')
  const [stopped, setStopped] = useState<Task | null>(null)
  const [busy, setBusy] = useState(false)
  const [note, setNote] = useState('')
  const [refused, setRefused] = useState('')
  const [asking, setAsking] = useState<Asking | null>(null)
  const [renaming, setRenaming] = useState<string | null>(null)
  const sequence = useRef(0)
  const shown = useRef({ version: -1, read: -1 })
  const taskRead = useRef(0)
  const sending = useRef(false)

  // The task whose item the batch is, read for its box.
  const readTask = (task: number) => {
    const n = ++taskRead.current
    api<Task>('GET', `/tasks/${task}`).then((t) => n === taskRead.current && setStopped(t), () => {})
  }
  // A read is numbered as it is sent: a higher version always wins, and of one version the later read.
  const apply = (b: BatchView, read: number) => {
    const s = shown.current
    if (b.version < s.version || (b.version === s.version && read < s.read)) return
    shown.current = { version: b.version, read }
    setBatch(b)
    if (b.needs_task !== null) readTask(b.needs_task)
  }
  const read = () => {
    const n = ++sequence.current
    return getBatch(id).then(
      (b) => {
        apply(b, n)
        setMissing('')
      },
      (e: unknown) => {
        setMissing(message(e))
        if (e instanceof ApiError && e.status === 404) setBatch(null)
      },
    )
  }

  useStream((ids) => {
    if (!ids || !batch || batch.task_ids.some((t) => ids.has(t))) void read()
  })

  if (!batch) {
    return (
      <div className="page task-page batch-page">
        {missing ? <p role="alert" className="refused">{missing}</p> : <p className="mono" role="status">Loading batch…</p>}
      </div>
    )
  }

  // One write with the batch as it was read; a 409 is never sent again, only read and said.
  async function write(send: (b: BatchView) => Promise<BatchView | undefined>, done?: (b: BatchView) => string) {
    if (sending.current || !batch) return
    sending.current = true
    setBusy(true)
    setAsking(null)
    setNote('')
    setRefused('')
    const n = ++sequence.current
    try {
      const b = await send(batch)
      if (!b) return navigate('/board')
      apply(b, n)
      setRenaming(null)
      if (done) setNote(done(b))
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) setNote(changed)
      else setRefused(message(e))
      await read()
    } finally {
      sending.current = false
      setBusy(false)
    }
  }

  const { can, pull_request: pr } = batch
  const n = batch.tasks.length
  const draft = batch.status === 'draft'
  const index = batch.started_at && !batch.complete && batch.status !== 'cancelled' ? batch.tasks.findIndex((t) => t.mark !== 'verified') : -1
  const current = index >= 0 ? batch.tasks[index] : null
  const pos = index + 1
  const holds = holdsOf(batch.verified)
  const item = batch.needs_task !== null && stopped?.id === batch.needs_task ? stopped : null
  // A stop of the current task holds the batch's actions; a complete batch's item is the watcher's own.
  const stop = item !== null && item.needs !== '' && !batch.complete

  const button = (name: string, onClick: () => void, kind = '') => (
    <button key={name} className={kind ? `btn ${kind}` : 'btn'} disabled={busy} onClick={onClick}>
      {name}
    </button>
  )
  const batchActs = [
    can.skip && button('Skip this task', () => setAsking('skip')),
    can.finish && button('Finish here', () => setAsking('finish')),
    can.cancel && button(stop ? 'Cancel the batch' : 'Cancel batch', () => setAsking('cancel'), 'danger'),
  ].filter(Boolean)
  const headActs = [
    can.rename && button('Rename', () => setRenaming(batch.name)),
    can.start && button('Start', () => void write((b) => actOnBatch(b, 'start')), 'primary'),
    can.delete && button('Delete batch', () => setAsking('delete'), 'danger'),
    ...(stop ? [] : batchActs),
  ].filter(Boolean)
  const rename = renaming !== null && (
    <form
      className="page-head page-heading rename"
      onSubmit={(e) => {
        e.preventDefault()
        if (renaming.trim()) void write((b) => editBatch(b, { name: renaming.trim() }))
      }}
    >
      <span className="field title-field">
        <input
          aria-label="Name"
          autoFocus
          value={renaming}
          onChange={(e) => setRenaming(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Escape') setRenaming(null)
          }}
        />
      </span>
      <span className="acts">
        <button type="button" className="btn" onClick={() => setRenaming(null)}>
          Cancel
        </button>
        <button className="btn primary" disabled={busy || !renaming.trim()}>
          Save
        </button>
      </span>
    </form>
  )

  const waits = [
    current && pos < n && `${cap(tasks(pos + 1, n))} ${pos + 1 === n ? 'waits' : 'wait'}.`,
    pr && `Pull request ${pr.number}, ${state(pr, batch.complete)}, holds ${holds.toLowerCase()}.`,
  ].filter(Boolean).join(' ')
  const box = item && (
    <NeedsBox
      task={item}
      onTask={(t) => {
        setStopped(t)
        void read()
      }}
      batch={{ place: `task ${batch.tasks.findIndex((t) => t.id === item.id) + 1} of ${n}`, acts: stop && batchActs, wait: stop ? waits : '' }}
    />
  )

  const prFacts = pr ? (
    <PullRequestFacts pr={pr} state={state(pr, batch.complete)} holds={holds}>
      {current && <p className="small">{current.status === 'blocked' ? `Task ${pos} is not in it.` : `Task ${pos}'s change joins it once it is verified.`}</p>}
    </PullRequestFacts>
  ) : (
    (draft || current) && (
      <section>
        <h3>Pull request</h3>
        <div className="small">None yet. It opens as a draft when task 1 is verified.</div>
      </section>
    )
  )
  const cost = batch.started_at && (
    <section>
      <h3>Cost and use</h3>
      <dl className="kv">
        <Estimate view={batch} />
        <dt>Time</dt>
        <dd>{duration(batch.duration_ms) + (batch.status === 'running' ? ' so far' : '')}</dd>
        {batch.tasks.map(({ agent, id, tokens, turns }) => agent && (
          <Fragment key={id}>
            <dt><Link to={`/tasks/${id}`}>#{id}</Link></dt>
            <dd>
              {harnessName(agent)} · {role(agent.model, agent.effort)}
              <br />
              <span className="dim">{turns} turns · {tokens?.toLocaleString()} tokens</span>
            </dd>
          </Fragment>
        ))}
      </dl>
      <MissingCost view={batch} />
    </section>
  )
  const fold = (title: string, facts: ReactNode) =>
    facts && (
      <details className="acc">
        <summary>{title}</summary>
        {facts}
      </details>
    )

  const taskList = (
    <>
      <h2 className="sec">
        Tasks <span className="dim">in the order they run</span>
      </h2>
      {note && (
        <p role="status" className="note">
          {note}
        </p>
      )}
      {refused && (
        <p role="alert" className="refused">
          {refused}
        </p>
      )}
      <Order
        batch={batch}
        current={current?.id ?? null}
        busy={busy}
        onOrder={(order) => write((b) => editBatch(b, { tasks: order }))}
        onTakeOut={(task) => {
          const t = batch.tasks.find((x) => x.id === task)!
          void write((b) => editBatch(b, { tasks: b.task_ids.filter((x) => x !== task) }), () => `Task ${t.id}, ${t.title}, is out of the batch and a plain draft again.`)
        }}
      />
      {can.edit && (
        <>
          <button className="btn link add" disabled={busy} onClick={() => setAsking('add')}>
            <AddIcon />
            Add a task
          </button>
          <p className="small">
            {draft
              ? 'Drag a task by its grip to set the order. A task is edited on its own page. Taking one out leaves it a plain draft.'
              : 'Tasks whose turn has not come can still be moved, edited on their own page or taken out. Taking one out leaves it a plain draft.'}
          </p>
        </>
      )}
    </>
  )

  return (
    <div className="page task-page batch-page">
      {rename || (
        <PageHead
          title={batch.name}
          group={<><Link to="/board">Board</Link> / {batch.project} / Batch #{batch.id}</>}
          meta={
            <>
              <StatusMark status={batch.status} />
              <span>{draft ? `${n} ${n === 1 ? 'task' : 'tasks'}, not started` : `${batch.verified} of ${n} verified`}</span>
              {pr && (
                <span>
                  pull request{' '}
                  <a href={pr.url} target="_blank" rel="noreferrer">
                    {pr.number}
                  </a>
                  , {state(pr, batch.complete)}
                </span>
              )}
              {!narrow && batch.started_at && <code>{batch.branch}</code>}
              {batch.started_at && <span><EstimateSummary view={batch} /></span>}
            </>
          }
        >
          {!narrow && headActs.length > 0 && headActs}
        </PageHead>
      )}
      {/* A stop that needs no person, such as a usage limit, has no box: the wait says the batch goes on by itself. */}
      {batch.needs_task === null && batch.waiting && <p className="waitline">{batch.waiting}</p>}
      {draft && n > 0 && !can.start && (
        <p className="waitline cannot-start">Start needs the publish switch of {batch.project} on: a batch's tasks go into one pull request.</p>
      )}
      {box}
      {narrow ? (
        <>
          {taskList}
          {fold('Pull request', prFacts)}
          {fold('Cost and use', cost)}
          {!rename && headActs.length > 0 && <div className="foot-acts">{headActs}</div>}
        </>
      ) : (
        <div className="task-grid">
          <div>{taskList}</div>
          <aside className="rail">
            {prFacts}
            {cost}
          </aside>
        </div>
      )}
      {asking === 'add' ? (
        <AddTasks
          batch={batch}
          onClose={() => setAsking(null)}
          onNewTask={() => navigate('/new')}
          onAdd={(ids) =>
            void write(
              (b) => editBatch(b, { tasks: [...b.task_ids, ...ids] }),
              (b) => (ids.length === 1 ? `Task ${ids[0]} joined at the end, as task ${b.tasks.length}.` : `${ids.length} tasks joined at the end.`),
            )
          }
        />
      ) : (
        asking && <Ask what={asking} batch={batch} pos={pos} holds={holds} onClose={() => setAsking(null)} onGo={() => void write((b) => actOnBatch(b, asking))} />
      )}
    </div>
  )
}

// Each of the four asks first and says what will happen.
function Ask({ what, batch, pos, holds, onClose, onGo }: {
  what: 'skip' | 'finish' | 'cancel' | 'delete'
  batch: BatchView
  pos: number
  holds: string
  onClose: () => void
  onGo: () => void
}) {
  const { name, pull_request: pr } = batch
  const n = batch.tasks.length
  const kept = holds.toLowerCase()
  const words = {
    skip: {
      title: `Skip task ${pos}?`,
      text:
        `Task ${pos}, ${batch.tasks[pos - 1]?.title}, is cancelled and taken out of the batch, and the next task starts from ` +
        (pos > 1 ? `the commit task ${pos - 1} left.` : "the batch's base commit.") +
        (pr ? ` Pull request ${pr.number} keeps ${kept}.` : ''),
      keep: 'Keep the task',
      go: 'Skip this task',
    },
    finish: {
      title: `Finish ${name} here?`,
      text:
        (pos > 0 ? `Task ${pos} is cancelled and taken out` + (pos < n ? `, and ${tasks(pos + 1, n)} ${pos + 1 === n ? 'is' : 'are'} taken out as plain drafts. ` : '. ') : '') +
        (pr ? `Pull request ${pr.number} is marked ready for review with ${kept}, and a person merges it as any other.` : `The batch is complete with ${kept}.`),
      keep: 'Keep the batch',
      go: 'Finish here',
    },
    cancel: {
      title: `Cancel ${name}?`,
      text:
        'Its tasks that have started are cancelled, and those that have not are taken out as plain drafts.' +
        (pr ? ` Pull request ${pr.number} stays open with what it holds, and CAVU no longer watches it.` : ''),
      keep: 'Keep the batch',
      go: 'Cancel the batch',
    },
    delete: {
      title: `Delete ${name}?`,
      text: `${n === 1 ? 'Its task stays a plain draft' : `Its ${n} tasks stay plain drafts`}, with their details and images, and each can be started on its own. Nothing has run.`,
      keep: 'Keep the batch',
      go: 'Delete the batch',
    },
  }[what]
  return (
    <Dialog kind="warning" title={words.title} onClose={onClose}>
      <p className="ask">{words.text}</p>
      <div className="acts">
        <button className="btn" onClick={onClose}>
          {words.keep}
        </button>
        <button className="btn danger" onClick={onGo}>
          {words.go}
        </button>
      </div>
    </Dialog>
  )
}

function AddTasks({ batch, onClose, onNewTask, onAdd }: {
  batch: BatchView
  onClose: () => void
  onNewTask: () => void
  onAdd: (ids: number[]) => void
}) {
  const { drafts, error } = useFreeDrafts(batch.project)
  const [ticked, setTicked] = useState<ReadonlySet<number>>(new Set())
  const chosen = drafts?.filter((d) => ticked.has(d.id)).map((d) => d.id) ?? []
  const some = drafts !== null && drafts.length > 0
  return (
    <Dialog title="Add a task" onClose={onClose} className="pick-dialog">
      {some && (
        <>
          <p className="ask">Drafts of {batch.project} that are in no batch. They join at the end; move them into place on the list.</p>
          <DraftPicker
            drafts={drafts}
            ticked={ticked}
            onTick={(id, on) =>
              setTicked((t) => {
                const next = new Set(t)
                if (on) next.add(id)
                else next.delete(id)
                return next
              })
            }
          />
        </>
      )}
      {drafts?.length === 0 && (
        <NoDrafts project={batch.project} onNewTask={onNewTask}>
          A task joins a batch as a draft that is in no batch. Write it with New task first, then add it here.
        </NoDrafts>
      )}
      {error && (
        <p role="alert" className="refused">
          {error}
        </p>
      )}
      <div className="acts">
        <button className="btn" onClick={onClose}>
          Cancel
        </button>
        {some && (
          <button className="btn primary" disabled={chosen.length === 0} onClick={() => onAdd(chosen)}>
            Add
          </button>
        )}
      </div>
    </Dialog>
  )
}
