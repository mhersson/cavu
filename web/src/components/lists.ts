import { api, listBatches } from '../api/client.ts'
import type { BatchRow, Row, Status } from '../api/types.ts'

export const open: Status[] = ['draft', 'queued', 'running', 'blocked', 'in_review']
export const finishedLimit = 30

// The open tasks in no batch and the open batches, then with finished also the newest done and the newest cancelled
// tasks and every finished batch, of one project or of all. A batch's tasks are shown in its row.
export function readLists(finished: boolean, project = ''): Promise<{ tasks: Row[]; batches: BatchRow[] }> {
  const scope = '&batch=none' + (project ? '&project=' + encodeURIComponent(project) : '')
  const tail = `&order=newest&limit=${finishedLimit}` + scope
  const paths = ['/tasks?status=' + open.join(',') + scope]
  if (finished) paths.push('/tasks?status=done' + tail, '/tasks?status=cancelled' + tail)
  return Promise.all([
    Promise.all(paths.map((p) => api<{ tasks: Row[] }>('GET', p))),
    listBatches(finished ? [...open, 'done', 'cancelled'] : open, project),
  ]).then(([lists, batches]) => ({ tasks: lists.flatMap((l) => l.tasks), batches }))
}

// A finished list at its limit is the newest of more, so its count is not a total; batches are never limited.
export function count(status: Status, tasks: number, batches = 0): number | string {
  return !open.includes(status) && tasks === finishedLimit ? `newest ${finishedLimit}` : tasks + batches
}
