import { useState, type ReactNode } from 'react'
import type { Row } from '../api/types.ts'
import { AttachIcon } from './icons.tsx'
import './Drafts.css'

// Drafts to tick, with a search by number or title; a ticked draft the search hides stays ticked.
export function DraftPicker({ drafts, ticked, onTick }: {
  drafts: Row[]
  ticked: ReadonlySet<number>
  onTick: (id: number, on: boolean) => void
}) {
  const [search, setSearch] = useState('')
  const q = search.trim().toLowerCase()
  const exactId = /^#\d+$/.test(q)
  const shown = drafts.filter((d) => !q || (exactId ? q === '#' + d.id : q === String(d.id) || d.title.toLowerCase().includes(q)))
  return (
    <div className="drafts">
      <input
        type="search"
        aria-label="Search the drafts"
        placeholder="Search by title or #ID"
        value={search}
        onChange={(e) => setSearch(e.target.value)}
        // Enter ends a search; it does not send the form around it.
        onKeyDown={(e) => {
          if (e.key === 'Enter') e.preventDefault()
        }}
      />
      <div className="pick-list" role="group" aria-label="Drafts">
        {shown.map((d) => (
          <label key={d.id} className="pick">
            <input type="checkbox" checked={ticked.has(d.id)} onChange={(e) => onTick(d.id, e.target.checked)} />
            <span>
              <span className="pk-t">
                <span className="mono">#{d.id}</span>
                {d.title}
              </span>
              {(d.excerpt || d.image_count > 0) && (
                <span className="pk-d">
                  {d.image_count > 0 && (
                    <span className="img-count">
                      <AttachIcon />
                      {d.image_count} {d.image_count === 1 ? 'image' : 'images'}
                    </span>
                  )}
                  <span>{d.excerpt}</span>
                </span>
              )}
            </span>
          </label>
        ))}
        {shown.length === 0 && <p className="pick-none">No draft matches the search.</p>}
      </div>
    </div>
  )
}

// What a person sees in place of the drafts when a project has none in no batch.
export function NoDrafts({ project, onNewTask, children }: { project: string; onNewTask: () => void; children?: ReactNode }) {
  return (
    <div className="no-drafts">
      <b>{project} has no free draft</b>
      {children ?? 'A batch is made of drafts that are in no batch. Write its tasks with New task first, then make the batch.'}
      <div>
        <button type="button" className="btn primary" onClick={onNewTask}>
          New task
        </button>
      </div>
    </div>
  )
}
