import type { Settings } from '../../api/types.ts'

export const harnesses: [string, string][] = [['claude-code', 'Claude Code'], ['codex', 'Codex']]
export const modes: [string, string][] = [['subscription', 'A subscription'], ['key', 'A key and an endpoint']]

export const activeHarness = (s: Settings | null) => s?.settings.harness === 'codex' ? 'codex' : 'claude-code'

// Codex's subscription says nothing about a saved Claude credential.
export function claudeMode(s: Settings | null) {
  return s?.settings.harness === 'codex' ? s.claude_endpoint_mode ?? '' : String(s?.settings.endpoint_mode ?? '')
}

export function canKeepCredential(s: Settings, mode: string) {
  return !!mode && s.secrets.endpoint_credential && mode === (s.endpoint_credential_mode ?? claudeMode(s))
}

export function claudeReady(mode: string, credential: boolean, url: string, header: string) {
  return credential && (mode === 'subscription' || (mode === 'key' && !!url.trim() && !!header.trim()))
}

export function harnessReady(s: Settings, harness: string) {
  const active = harness === activeHarness(s)
  const model = active ? s.settings.model_work : s.other_models?.model_work
  if (s.chatgpt?.attempt || typeof model !== 'string' || !model.trim()) return false
  if (harness === 'codex') return (!active || s.settings.endpoint_mode === 'subscription') && s.chatgpt?.state === 'connected'
  const mode = claudeMode(s)
  return claudeReady(mode, canKeepCredential(s, mode), String(s.settings.endpoint_url ?? ''), String(s.settings.endpoint_auth_header ?? ''))
}
