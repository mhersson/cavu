import type { Settings } from '../../api/types.ts'

export const harnesses: [string, string][] = [['claude-code', 'Claude Code'], ['codex', 'Codex']]
export const modes: [string, string][] = [['subscription', 'A subscription'], ['key', 'A key and an endpoint']]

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
