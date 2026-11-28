import type { Batch, PullRequest } from '../api/types.ts'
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
