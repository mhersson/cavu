import type { Batch } from '../api/types.ts'
import { duration } from './time.ts'

// A task of a batch in a few words: its stop, else the time it ran, else its wait.
export function taskFact(t: Batch['tasks'][number]): string {
  if (t.stop_reason) return `Stopped: ${t.stop_reason.replaceAll('_', ' ').replace(/^ci\b/, 'CI')}`
  if (t.duration_ms > 0) return duration(t.duration_ms) + (t.status === 'running' ? ' so far' : '')
  return t.waiting
}
