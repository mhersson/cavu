import type { Agent } from '../api/types.ts'

export const harnessName = (a: Agent) => (a.harness === 'codex' ? 'Codex' : 'Claude Code')
export const role = (model: string, effort?: string) => effort ? model + ' · ' + effort : model
