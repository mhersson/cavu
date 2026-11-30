import { useEffect, useState, type FormEvent } from 'react'
import { useNavigate } from 'react-router'
import { api, createBatch } from '../api/client.ts'
import type { Project } from '../api/types.ts'
import Dialog from './Dialog.tsx'
import { DraftPicker, NoDrafts } from './Drafts.tsx'
import { useFreeDrafts } from './lists.ts'
import Field from './Field.tsx'
import './NewTaskDialog.css'
import './NewBatchDialog.css'

const message = (e: unknown) => (e instanceof Error ? e.message : String(e))

// The batch is made a draft: it starts only from its page, where its order is set. A task given is ticked from the start.
export function NewBatchForm({ project: shown = '', task, onCancel, onNewTask }: {
  project?: string
  task?: number
  onCancel?: () => void
  onNewTask: () => void
}) {
  const navigate = useNavigate()
  const [projects, setProjects] = useState<Project[]>([])
  const [project, setProject] = useState(shown)
  const [name, setName] = useState('')
  const [ticked, setTicked] = useState<ReadonlySet<number>>(() => new Set(task === undefined ? [] : [task]))
  const [error, setError] = useState('')
  const [sending, setSending] = useState(false)
  const { drafts, error: unread } = useFreeDrafts(project)

  useEffect(() => {
    api<{ projects: Project[] }>('GET', '/projects')
      .then((r) => {
        setProjects(r.projects)
        setProject((p) => (r.projects.some((x) => x.name === p) ? p : (r.projects[0]?.name ?? '')))
      })
      .catch((e: unknown) => setError(message(e)))
  }, [])

  // Only the shown project's ticked drafts are sent, in the order listed.
  const chosen = drafts?.filter((d) => ticked.has(d.id)).map((d) => d.id) ?? []
  const tick = (id: number, on: boolean) =>
    setTicked((t) => {
      const next = new Set(t)
      if (on) next.add(id)
      else next.delete(id)
      return next
    })

  // Enter in the name submits the form even where no Create is shown.
  const ready = !sending && name.trim() !== '' && chosen.length > 0

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!ready) return
    setSending(true)
    try {
      const b = await createBatch({ project, name: name.trim(), tasks: chosen })
      navigate(`/batches/${b.id}`)
    } catch (err) {
      setError(message(err))
      setSending(false)
    }
  }

  const empty = drafts?.length === 0
  return (
    <form className="new-task new-batch" onSubmit={(e) => void submit(e)}>
      <Field label="Name">
        <input autoFocus value={name} onChange={(e) => setName(e.target.value)} />
      </Field>
      <Field label="Project">
        <select value={project} onChange={(e) => setProject(e.target.value)}>
          {projects.map((p) => (
            <option key={p.name}>{p.name}</option>
          ))}
        </select>
      </Field>
      <div className="field-name">Tasks</div>
      {drafts && !empty && (
        <>
          <p className="new-task-hint">Drafts of {project} that are in no batch. Tick the steps of one piece of work; you set their order on the batch&apos;s page.</p>
          <DraftPicker drafts={drafts} ticked={ticked} onTick={tick} />
          <p className="new-task-hint picked">
            {chosen.length > 0 && `${chosen.length} ticked. `}The batch is made as a draft and starts only when you press Start on its page.
          </p>
        </>
      )}
      {empty && <NoDrafts project={project} onNewTask={onNewTask} />}
      {(error || unread) && (
        <p role="alert" className="new-task-error">
          {error || unread}
        </p>
      )}
      <div className={onCancel ? 'acts' : 'new-task-create'}>
        {onCancel && (
          <button type="button" className="btn" onClick={onCancel}>
            Cancel
          </button>
        )}
        {drafts && !empty && (
          <button className="btn primary" disabled={!ready}>
            Create
          </button>
        )}
      </div>
    </form>
  )
}

export function NewBatchDialog({ project, task, onClose, onNewTask }: { project?: string; task?: number; onClose: () => void; onNewTask: () => void }) {
  return (
    <Dialog title="New batch" onClose={onClose} className="pick-dialog">
      <NewBatchForm project={project} task={task} onCancel={onClose} onNewTask={onNewTask} />
    </Dialog>
  )
}
