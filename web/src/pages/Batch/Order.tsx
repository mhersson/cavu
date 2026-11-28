import { useId, useLayoutEffect, useRef, useState } from 'react'
import { Link } from 'react-router'
import type { Batch } from '../../api/types.ts'
import { taskFact } from '../../components/batch.ts'
import { GripIcon, LockIcon, PencilIcon, XIcon } from '../../components/icons.tsx'
import StatusMark from '../../components/StatusMark.tsx'

type Props = {
  batch: Batch
  current: number | null
  busy: boolean
  // One write of the whole list, whose promise settles once the batch it answers is shown.
  onOrder: (tasks: number[]) => Promise<void>
  onTakeOut: (task: number) => void
}

const shift = (order: number[], id: number, to: number) => {
  const rest = order.filter((x) => x !== id)
  rest.splice(to, 0, id)
  return rest
}

// The tasks in the order they run. A task that has not started moves among the others that have not by its grip: dragged
// with a pointer, or picked up with Space or Enter, moved with the arrow keys and put down with Space or Enter again.
export default function Order({ batch, current, busy, onOrder, onTakeOut }: Props) {
  const keys = useId()
  const list = useRef<HTMLOListElement>(null)
  const [held, setHeld] = useState<{ id: number; order: number[]; version: number; pointer: boolean; sent?: boolean } | null>(null)
  const free = (t: Batch['tasks'][number]) => batch.can.edit && (t.mark === 'draft' || t.mark === 'waiting')
  const byId = new Map(batch.tasks.map((t) => [t.id, t]))
  // A hold is of the batch as it was picked up: once the batch changes, or the held task can no longer move, it is
  // dropped, so a list read before a change is never sent with the version read after it.
  const heldTask = held && byId.get(held.id)
  const moving = held && held.version === batch.version && heldTask && free(heldTask) ? held : null
  const tasks = moving ? moving.order.flatMap((id) => byId.get(id) ?? []) : batch.tasks
  const first = tasks.findIndex(free)

  // A row moved in the page takes the focus from the grip it holds.
  useLayoutEffect(() => {
    if (!moving || moving.pointer) return
    const grip = list.current?.querySelector<HTMLButtonElement>(`[data-task="${moving.id}"]`)
    if (grip && document.activeElement !== grip) grip.focus()
  }, [moving])

  const pick = (id: number, pointer: boolean) => {
    if (!busy) setHeld({ id, order: batch.task_ids, version: batch.version, pointer })
  }
  const place = (to: number) =>
    setHeld((m) => m && !m.sent ? { ...m, order: shift(m.order, m.id, Math.max(first, Math.min(to, m.order.length - 1))) } : m)
  const drop = async () => {
    if (!moving || moving.sent) return
    if (moving.order.join() !== batch.task_ids.join()) {
      setHeld({ ...moving, sent: true })
      await onOrder(moving.order)
    }
    setHeld(null)
  }

  return (
    <>
      <ol className={moving ? 'batch-list moving' : 'batch-list'} aria-label="Tasks" ref={list}>
        {tasks.map((t, i) => {
          const movable = free(t)
          const here = moving?.id === t.id
          return (
            <li key={t.id} className={here ? 'held' : t.id === current ? 'now ' + t.mark : undefined} aria-current={t.id === current ? 'step' : undefined}>
              <span className="grip">
                {movable && (
                  <button
                    type="button"
                    data-task={t.id}
                    aria-label={`Move task ${i + 1}`}
                    aria-describedby={keys}
                    aria-pressed={here}
                    title="Drag to move it"
                    // A click from the keyboard or a screen reader has no detail; a pointer's is a drag's end.
                    onClick={(e) => {
                      if (e.detail !== 0) return
                      if (here) void drop()
                      else if (!moving) pick(t.id, false)
                    }}
                    // Focus taken elsewhere puts the task back; a row moved in the page blurs its grip with no new target.
                    onBlur={(e) => {
                      if (here && !moving.pointer && !moving.sent && e.relatedTarget && !list.current?.contains(e.relatedTarget)) setHeld(null)
                    }}
                    onKeyDown={(e) => {
                      if (!here || moving.pointer) return
                      if (e.key === 'ArrowUp' || e.key === 'ArrowDown') {
                        e.preventDefault()
                        place(i + (e.key === 'ArrowUp' ? -1 : 1))
                      } else if (e.key === 'Escape' && !moving.sent) {
                        e.preventDefault()
                        setHeld(null)
                      }
                    }}
                    onPointerDown={(e) => {
                      if (e.button !== 0 || moving) return
                      e.currentTarget.setPointerCapture?.(e.pointerId)
                      pick(t.id, true)
                    }}
                    onPointerMove={(e) => {
                      if (!here || !moving.pointer) return
                      // The place is how many of the other rows lie above the pointer.
                      let to = 0
                      ;[...list.current!.children].forEach((row, j) => {
                        const r = row.getBoundingClientRect()
                        if (tasks[j].id !== t.id && r.top + r.height / 2 < e.clientY) to++
                      })
                      place(to)
                    }}
                    onPointerUp={() => {
                      if (here && moving.pointer) void drop()
                    }}
                    onPointerCancel={() => {
                      if (here && moving.pointer && !moving.sent) setHeld(null)
                    }}
                  >
                    <GripIcon />
                  </button>
                )}
              </span>
              <span className="pos">{i + 1}</span>
              <StatusMark status={t.mark} />
              <Link className="t" to={`/tasks/${t.id}`}>
                {t.title}
              </Link>
              <span className={t.needs_you ? 'f act' : 'f'}>{taskFact(t)}</span>
              <span className="tools">
                {movable ? (
                  <>
                    <Link aria-label={`Edit task ${i + 1}`} title="Edit it on its page" to={`/tasks/${t.id}?edit=1`}>
                      <PencilIcon />
                    </Link>
                    <button type="button" aria-label={`Take task ${i + 1} out of the batch`} title="Take it out; it stays a draft" disabled={busy} onClick={() => onTakeOut(t.id)}>
                      <XIcon />
                    </button>
                  </>
                ) : (
                  <span className="lock" role="img" aria-label="Keeps its place" title="It has started and keeps its place">
                    <LockIcon />
                  </span>
                )}
              </span>
            </li>
          )
        })}
      </ol>
      <p id={keys} hidden>
        Space or Enter picks the task up, the arrow keys move it, Space or Enter puts it down, and Escape puts it back.
      </p>
    </>
  )
}
