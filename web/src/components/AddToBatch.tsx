import { useEffect, useRef, useState } from 'react'
import { api, ApiError, editBatch, listBatches } from '../api/client.ts'
import { useStream } from '../api/stream.ts'
import type { Batch, BatchRow, Task } from '../api/types.ts'
import { batchMax, whyNot } from './batch.ts'
import Dialog from './Dialog.tsx'
import './Drafts.css'
import './AddToBatch.css'

const message = (e: unknown) => (e instanceof Error ? e.message : String(e))

// A rename or a reorder of a batch records no task event, so the chooser also reads again on its own this often.
export const refreshMs = 5000

const blocked = (t: Task) => whyNot(t, t.dependencies.length)

const fits = (b: BatchRow, task: number) => b.status === 'draft' && b.size < batchMax && !b.task_ids.includes(task)

// Why a batch picked earlier can no longer take the task, as the newest read shows it.
function lost(now: BatchRow | undefined, task: number) {
  if (!now) return 'it has started or been deleted'
  if (now.task_ids.includes(task)) return 'it holds the task already'
  return `it holds ${batchMax} tasks, the most a batch holds`
}

type Seen = { task: Task | null; batches: BatchRow[] | null; error: string; free: boolean }

// The task and the project's draft batches are read again on every burst of events and every refreshMs while the tab
// shows, so the choice is made from the newest; the write sends the version read, so an edit made meanwhile by another
// hand is refused, never overwritten.
export default function AddToBatch({ task: id, project, onClose, onAdded, onNewBatch }: {
  task: number
  project: string
  onClose: () => void
  onAdded: (b: Batch) => void
  onNewBatch: () => void
}) {
  const [seen, setSeen] = useState<Seen>({ task: null, batches: null, error: '', free: false })
  // The batch as it was when picked, kept for its name and version once a read changes or drops it.
  const [chosen, setChosen] = useState<BatchRow | null>(null)
  const [note, setNote] = useState('')
  const [refused, setRefused] = useState('')
  const [busy, setBusy] = useState(false)
  const sequence = useRef(0)
  // The read whose task and batches are shown, and the read whose outcome the error line says, each the newest so far.
  const shown = useRef(0)
  const said = useRef(0)
  const out = useRef(0)
  const sending = useRef(false)

  // Reads are numbered as sent, so a busy stream, whose reads each go out before the one before comes back, still
  // shows each. An older read that succeeds shows its task and batches but does not clear a newer read's error.
  const read = () => {
    const n = ++sequence.current
    out.current++
    return Promise.all([api<Task>('GET', `/tasks/${id}`), listBatches(['draft'], project)])
      .then(
        ([task, batches]) => {
          const fresh = n > shown.current
          const newest = n > said.current
          if (fresh) shown.current = n
          if (newest) said.current = n
          if (fresh) setSeen((s) => ({ task, batches, error: newest ? '' : s.error, free: s.free || blocked(task) === '' }))
          return { task, batches }
        },
        (e: unknown) => {
          if (n > said.current) {
            said.current = n
            setSeen((s) => ({ ...s, error: message(e) }))
          }
          return null
        },
      )
      .finally(() => out.current--)
  }
  useStream(() => void read())

  // A timer's read waits for those out to come back, so a slow server is asked once at a time.
  const latest = useRef(read)
  useEffect(() => {
    latest.current = read
  })
  useEffect(() => {
    const visible = () => document.visibilityState === 'visible'
    const timer = setInterval(() => {
      if (out.current === 0 && visible()) void latest.current()
    }, refreshMs)
    const back = () => {
      if (visible()) void latest.current()
    }
    document.addEventListener('visibilitychange', back)
    return () => {
      clearInterval(timer)
      document.removeEventListener('visibilitychange', back)
    }
  }, [])

  const { task, batches } = seen
  const why = task ? blocked(task) : ''
  const open = batches?.filter((b) => fits(b, id)) ?? []
  const picked = chosen ? open.find((b) => b.id === chosen.id) : undefined
  const close = () => {
    if (!sending.current) onClose()
  }

  // One write, from the batch as last read; a refused one is never sent again, only read and explained.
  async function add(b: BatchRow) {
    if (sending.current) return
    sending.current = true
    setBusy(true)
    setNote('')
    setRefused('')
    try {
      onAdded(await editBatch(b, { tasks: [...b.task_ids, id] }))
    } catch (e) {
      const fresh = await read()
      setChosen(fresh?.batches.find((x) => x.id === b.id) ?? b)
      // A task that can no longer join says so in its own line.
      if (fresh && blocked(fresh.task)) return
      if (e instanceof ApiError && e.status === 409) setNote(`${b.name} changed meanwhile, so task ${id} was not added. The batches are shown as they are now.`)
      else setRefused(message(e))
    } finally {
      sending.current = false
      setBusy(false)
    }
  }

  let drift = ''
  if (chosen && batches && !why && !picked) drift = `${chosen.name} changed meanwhile and can no longer take it: ${lost(batches.find((b) => b.id === chosen.id), id)}.`
  else if (chosen && picked && picked.version !== chosen.version)
    drift = `${chosen.name} changed meanwhile${picked.name === chosen.name ? '' : `, and is now named ${picked.name}`}. It is shown as it is now, and the task joins after the tasks it holds now.`
  const list = task && !why && batches && open.length > 0

  return (
    <Dialog title={`Add task ${id} to a batch`} onClose={close} className="pick-dialog add-to-batch">
      {task && why && (
        <p className="ask">
          Task {id} {seen.free ? 'changed meanwhile and cannot join a batch now' : 'cannot join a batch'}: {why}.
        </p>
      )}
      {list && (
        <>
          <p className="ask">Draft batches of {project}. The task joins at the end, after the tasks the batch holds; their order stays.</p>
          <div className="pick-list" role="radiogroup" aria-label="Draft batches">
            {batches.map((b) => (
              <label key={b.id} className="pick">
                <input
                  type="radio"
                  name="batch"
                  checked={picked?.id === b.id}
                  disabled={busy || !fits(b, id)}
                  onChange={() => {
                    setChosen(b)
                    setNote('')
                    setRefused('')
                  }}
                />
                <span>
                  <span className="pk-t">{b.name}</span>
                  <span className="pk-d">
                    <span>
                      {b.size} {b.size === 1 ? 'task' : 'tasks'}
                      {fits(b, id) ? `. It joins as task ${b.size + 1}.` : `, the most a batch holds.`}
                    </span>
                  </span>
                </span>
              </label>
            ))}
          </div>
        </>
      )}
      {task && !why && batches && open.length === 0 && (
        <div className="no-drafts">
          <b>{project} has no draft batch that can take it</b>
          {batches.length === 0
            ? 'A task joins a batch that has not started. Make one with this task in it.'
            : `Its draft batches hold ${batchMax} tasks each, the most a batch holds. Make a new one with this task in it.`}
          <div>
            <button type="button" className="btn primary" onClick={onNewBatch}>
              New batch
            </button>
          </div>
        </div>
      )}
      {(drift || note) && (
        <p role="status" className="note">
          {[drift, note].filter(Boolean).join(' ')}
        </p>
      )}
      {(refused || seen.error) && (
        <p role="alert" className="refused">
          {refused || seen.error}
        </p>
      )}
      <div className="acts">
        <button className="btn" disabled={busy} onClick={close}>
          Cancel
        </button>
        {list && (
          <button className="btn primary" disabled={busy || !picked} onClick={() => picked && void add(picked)}>
            Add
          </button>
        )}
      </div>
    </Dialog>
  )
}
