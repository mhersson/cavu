import { useEffect, useState } from 'react'
import { api, listBatches } from '../api/client.ts'
import { held } from './batch.ts'
import type { BatchRow, Row, Status } from '../api/types.ts'

export const open: Status[] = ['draft', 'queued', 'running', 'blocked', 'in_review']
export const finishedLimit = 30

// The open tasks in no batch and the open batches, then with finished also the newest done and the newest cancelled
// tasks and batches, of one project or of all. A batch's tasks are shown in its row.
export function readLists(finished: boolean, project = ''): Promise<{ tasks: Row[]; batches: BatchRow[] }> {
  const scope = '&batch=none' + (project ? '&project=' + encodeURIComponent(project) : '')
  const tail = `&order=newest&limit=${finishedLimit}` + scope
  const paths = ['/tasks?status=' + open.join(',') + scope]
  const batches = [listBatches(open, project)]
  if (finished) {
    paths.push('/tasks?status=done' + tail, '/tasks?status=cancelled' + tail)
    batches.push(listBatches(['done'], project, finishedLimit), listBatches(['cancelled'], project, finishedLimit))
  }
  return Promise.all([Promise.all(paths.map((p) => api<{ tasks: Row[] }>('GET', p))), Promise.all(batches)])
    .then(([lists, rows]) => ({ tasks: lists.flatMap((l) => l.tasks), batches: rows.flat() }))
}

// A finished list at its limit is the newest of more, so its count is not a total.
export function count(status: Status, tasks: number, batches = 0): number | string {
  const capped = !open.includes(status) && (tasks === finishedLimit || batches === finishedLimit)
  return capped ? `newest ${tasks + batches}` : tasks + batches
}

const message = (e: unknown) => (e instanceof Error ? e.message : String(e))

// A project's drafts that are in no batch, the tasks a batch is made of, but those whose imported issue is held for its
// screen, which join none: null until read.
export function useFreeDrafts(project: string): { drafts: Row[] | null; error: string } {
  const [read, setRead] = useState<{ project: string; drafts: Row[] | null; error: string }>({ project: '', drafts: null, error: '' })
  useEffect(() => {
    if (!project) return
    let current = true
    api<{ tasks: Row[] }>('GET', `/tasks?status=draft&batch=none&project=${encodeURIComponent(project)}`).then(
      (r) => current && setRead({ project, drafts: r.tasks.filter((t) => !held(t.issue)), error: '' }),
      (e: unknown) => current && setRead({ project, drafts: null, error: message(e) }),
    )
    return () => {
      current = false
    }
  }, [project])
  return read.project === project ? read : { drafts: null, error: '' }
}
