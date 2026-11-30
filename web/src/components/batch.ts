import type { Batch, BatchPlace, Issue, PullRequest, Status } from '../api/types.ts'
import { duration } from './time.ts'

export const cap = (s: string) => s[0].toUpperCase() + s.slice(1)

// "task 3", "tasks 3 and 4" or "tasks 3 to 7".
export const tasks = (a: number, b: number) => (a === b ? `task ${a}` : `tasks ${a} ${b === a + 1 ? 'and' : 'to'} ${b}`)

// A batch's pull request holds its verified tasks, which are always its first.
export const holds = (verified: number) => (verified > 0 ? cap(tasks(1, verified)) : 'No task yet')

// A batch's pull request is a draft until the batch is complete; after that, ready says it is marked ready and checks passed.
export const prState = (pr: PullRequest, complete: boolean) =>
  pr.state !== 'open' ? pr.state : pr.ready ? 'ready for review' : complete ? 'open' : 'a draft'

// A task of a batch in a few words: its stop, else the time it ran, else its wait.
export function taskFact(t: Batch['tasks'][number]): string {
  if (t.stop_reason) return `Stopped: ${t.stop_reason.replaceAll('_', ' ').replace(/^ci\b/, 'CI')}`
  if (t.duration_ms > 0) return duration(t.duration_ms) + (t.status === 'running' ? ' so far' : '')
  return t.waiting
}

// The server's cap on a batch's tasks.
export const batchMax = 50

// Why the task, a task's view or its row, cannot join a batch, '' when it can: as the server checks, a draft in no batch
// that depends on no task, and that came from no issue that is held for its screen.
export function whyNot(t: { status: Status; batch: BatchPlace | null; issue?: Issue | null }, dependencies: number): string {
  if (t.status !== 'draft') return `it is ${t.status.replace('_', ' ')}, and only a draft joins a batch`
  if (held(t.issue)) return t.issue?.screen === 'flagged' ? 'the screen flagged its issue, which a person approves first' : 'its issue has not passed its screen yet'
  if (t.batch) return `it is in ${t.batch.name} already`
  if (dependencies > 0) return "it depends on other tasks, and a task of a batch runs in the batch's order instead. Empty its Depends on with Edit on its page first"
  return ''
}

// What a join did, said where the person pressed Add.
export const joinedLine = (b: Batch, task: number) => `Task ${task} joined ${b.name} as task ${b.task_ids.indexOf(task) + 1} of ${b.task_ids.length}.`

// An imported issue that has neither passed its screen nor been approved holds its task: it may not start or join a batch.
export const held = (issue?: Issue | null) => issue != null && issue.screen !== 'passed' && issue.screen !== 'approved'
