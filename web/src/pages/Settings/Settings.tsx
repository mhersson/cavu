import { useEffect, useState, type ReactNode } from 'react'
import { useLocation } from 'react-router'
import { api } from '../../api/client.ts'
import type { Settings as Saved } from '../../api/types.ts'
import ChatGPT from '../../components/ChatGPT.tsx'
import { GitHubIcon, SymbolIcon } from '../../components/icons.tsx'
import PageHead from '../../components/PageHead.tsx'
import { useChatGPT } from '../../components/useChatGPT.ts'
import { useNarrow } from '../../components/useNarrow.ts'
import { palettes, useLook } from '../../theme/theme.ts'
import type { Look } from '../../theme/theme.ts'
import Choice from './Choice.tsx'
import Credentials from './Credentials.tsx'
import { activeHarness, canKeepCredential, claudeMode, claudeReady, harnesses, modes } from './harness.ts'
import Notifications from './Notifications.tsx'
import './Settings.css'

const icons: Record<string, ReactNode> = {
  endpoint: <SymbolIcon name="terminal" />,
  models: <SymbolIcon name="box" />,
  limits: <SymbolIcon name="clock" />,
  github: <GitHubIcon />,
  commits: <SymbolIcon name="branch" />,
  server: <SymbolIcon name="settings" />,
  browser: <SymbolIcon name="screen" />,
}

const themes: [Look['theme'], string][] = [
  ['light', 'Light'],
  ['dark', 'Dark'],
  ['system', 'System'],
]

// keys is one key, or a model and its effort; a secret row's keys are secrets.
// A keyOnly row is dimmed for a Claude subscription and hidden for Codex.
type Row = { label: string; keys: string[]; mono?: boolean; keyOnly?: boolean; options?: [string, string][]; secret?: boolean }

type Section = { id: string; title: string; rows: Row[]; notes?: ReactNode[]; rest?: boolean; credentials?: boolean }

type Patch = { settings?: Record<string, string | null>; secrets?: Record<string, string> }

const roles: Row[] = [
  { label: 'Work', keys: ['model_work', 'effort_work'] },
  { label: 'Review', keys: ['model_review', 'effort_review'] },
  { label: 'Late fix rounds', keys: ['model_strong', 'effort_strong'] },
]
const roleKeys = new Set(roles.flatMap((r) => r.keys))

const layout: Section[] = [
  {
    id: 'endpoint',
    title: 'Model endpoint',
    rows: [
      { label: 'Harness', keys: ['harness'], options: harnesses },
      { label: 'Mode', keys: ['endpoint_mode'], options: modes },
      { label: 'Endpoint address', keys: ['endpoint_url'], mono: true, keyOnly: true },
      { label: 'Auth header', keys: ['endpoint_auth_header'], mono: true, keyOnly: true },
      { label: 'Credential', keys: ['endpoint_credential'], secret: true },
    ],
  },
  { id: 'models', title: 'Models', rows: roles },
  {
    id: 'limits',
    title: 'Limits',
    rows: [
      { label: 'A task, minutes', keys: ['task_timeout_minutes'] },
      { label: 'A task, turns', keys: ['task_max_turns'] },
      { label: 'Verify, minutes', keys: ['verify_timeout_minutes'] },
      { label: 'Checks on a pull request, minutes', keys: ['ci_timeout_minutes'] },
      { label: 'Tasks at once', keys: ['concurrency'] },
      { label: 'A task, dollars', keys: ['task_budget_usd'], keyOnly: true },
      { label: 'A day, dollars', keys: ['daily_budget_usd'], keyOnly: true },
      { label: 'Model prices', keys: ['model_prices'], mono: true, keyOnly: true },
    ],
  },
  { id: 'github', title: 'GitHub', rows: [], credentials: true },
  {
    id: 'commits',
    title: 'Commits',
    rows: [
      { label: 'Name', keys: ['commit_name'] },
      { label: 'Email', keys: ['commit_email'] },
    ],
  },
  {
    id: 'server',
    title: 'The server',
    rest: true,
    rows: [
      { label: 'Container runtime', keys: ['runtime'], mono: true },
      { label: 'CA bundle', keys: ['ca_bundle_path'], mono: true },
      { label: 'Listens on', keys: ['listen_address'], mono: true },
      { label: 'Skills directory', keys: ['skills_path'], mono: true },
      { label: 'Instructions file', keys: ['instructions_path'], mono: true },
    ],
    notes: [
      'The container runtime, the CA bundle and the listen address take effect when the server starts again.',
      <>
        API tokens and the password are made on the server's command line: <code>cavu token add NAME</code> and <code>cavu user set NAME &lt; FILE</code>.
      </>,
    ],
  },
]

// The hint of a key whose default is "", by why it has none.
const hints: Record<string, string> = {
  model_work: 'required',
  commit_name: 'required',
  commit_email: 'required',
  endpoint_url: 'required',
  endpoint_auth_header: 'required',
  effort_work: "the agent's default",
  runtime: 'docker, else podman',
  task_budget_usd: 'no cap',
  daily_budget_usd: 'no cap',
  model_prices: 'none',
  ca_bundle_path: 'none',
  skills_path: 'none',
  instructions_path: 'none',
}

// forge_app_id is the GitHub section's.
const placed = new Set(['forge_app_id', ...layout.flatMap((s) => s.rows.flatMap((r) => r.keys))])

function sections(defaults: Record<string, string>, codex: boolean, switching: boolean): Section[] {
  const rest = Object.keys(defaults)
    .filter((k) => !placed.has(k))
    .sort()
    .map((k) => ({ label: k, keys: [k], mono: true }))
  return layout.filter((s) => !(switching && s.id === 'models')).map((s) => {
    if (s.rest) return { ...s, rows: [...s.rows, ...rest] }
    if (s.id === 'endpoint') return { ...s, rows: codex ? s.rows.filter((r) => r.keys[0] === 'harness') : s.rows }
    if (s.id === 'limits') return codex
      ? { ...s, rows: s.rows.filter((r) => !r.keyOnly) }
      : { ...s, notes: ['The three limits in dollars hold only with a key and an endpoint.'] }
    return s
  })
}

const line = (e: unknown) => (e instanceof Error ? e.message : String(e))

export default function Settings() {
  const [look, setLook] = useLook()
  const narrow = useNarrow()
  const [saved, setSaved] = useState<Saved | null>(null)
  const [failed, setFailed] = useState('')
  const { state } = useLocation()
  const [typed, setTyped] = useState((): Record<string, string> => {
    const choice = harnesses.find(([id]) => id === state?.harness)
    return choice ? { harness: choice[0] } : {}
  })
  const [refused, setRefused] = useState<Record<string, string>>({})
  const [sending, setSending] = useState<Record<string, boolean>>({})
  const chat = useChatGPT(saved?.chatgpt, (chatgpt) => setSaved((s) => s && { ...s, chatgpt }))

  useEffect(() => {
    api<Saved>('GET', '/settings').then(setSaved, (e: unknown) => setFailed(line(e)))
  }, [])

  const current = activeHarness(saved)
  const harness = typed.harness ?? current
  const switching = harness !== current
  const codex = harness === 'codex'
  const mode = codex ? 'subscription' : typed.endpoint_mode ?? claudeMode(saved)
  const off = (r: Row) => !!r.keyOnly && mode !== 'key'

  // Keep the two harnesses' model drafts separate until a switch is saved.
  const draft = (k: string) => switching && roleKeys.has(k) ? 'new-' + k : k
  const was = (k: string) => {
    const v = switching && roleKeys.has(k) ? saved?.other_models?.[k] : saved?.settings[k]
    return v === undefined ? '' : typeof v === 'string' ? v : JSON.stringify(v)
  }
  const value = (k: string) => {
    if (k === 'harness') return harness
    if (k === 'endpoint_mode') return mode
    return typed[draft(k)] ?? was(k)
  }
  function type(k: string, v: string) {
    setTyped((t) => {
      const next = { ...t, [draft(k)]: v }
      if (k === 'endpoint_mode' && mode !== v) delete next.endpoint_credential
      // An unrelated save can refresh the defaults while the owner types.
      if (k === 'endpoint_credential' && !(k in t)) {
        next.endpoint_mode = mode
        if (mode === 'key') {
          next.endpoint_url = value('endpoint_url')
          next.endpoint_auth_header = value('endpoint_auth_header')
        }
      }
      return next
    })
  }

  const switchingHere = (s: Section) => s.id === 'endpoint' && switching

  // A slower response from another section must not restore a cancelled attempt.
  function updated(next: Saved) {
    setSaved((s) => s?.chatgpt === saved?.chatgpt ? next : { ...next, chatgpt: s?.chatgpt })
  }

  // A dimmed row sends nothing, so going back to a subscription sends the mode alone.
  function patch(s: Section): Patch {
    const settings: Record<string, string | null> = {}
    const secrets: Record<string, string> = {}
    for (const r of switchingHere(s) ? [...s.rows, ...roles] : s.rows) {
      if (off(r)) continue
      for (const k of r.keys) {
        const t = typed[draft(k)]
        if (r.secret) {
          if (t) secrets[k] = t
        } else if (k === 'harness') {
          if (switching) settings.harness = harness
        } else if (t !== undefined && t !== was(k)) settings[k] = t || null
      }
    }
    if (switchingHere(s)) settings.endpoint_mode = mode
    if (secrets.endpoint_credential) {
      settings.harness = harness
      settings.endpoint_mode = mode
      if (mode === 'key') {
        settings.endpoint_url = value('endpoint_url')
        settings.endpoint_auth_header = value('endpoint_auth_header')
      }
    }
    const p: Patch = {}
    if (Object.keys(settings).length > 0) p.settings = settings
    if (Object.keys(secrets).length > 0) p.secrets = secrets
    return p
  }

  async function save(s: Section, p: Patch) {
    setSending((b) => ({ ...b, [s.id]: true }))
    setRefused((r) => ({ ...r, [s.id]: '' }))
    try {
      updated(await api<Saved>('PATCH', '/settings', p))
      const rows = switchingHere(s) ? layout.filter((part) => part.id === 'endpoint' || part.id === 'models').flatMap((part) => part.rows) : s.rows
      const mine = new Set(rows.flatMap((r) => r.keys))
      if (switchingHere(s)) for (const k of roleKeys) mine.add(draft(k))
      setTyped((t) => Object.fromEntries(Object.entries(t).filter(([k]) => !mine.has(k))))
    } catch (e) {
      setRefused((r) => ({ ...r, [s.id]: line(e) }))
    }
    setSending((b) => ({ ...b, [s.id]: false }))
  }

  // The input stays open while typed holds the secret's name, even as "".
  function secret(d: Saved, k: string, id: string) {
    return k in typed ? (
      <input id={id} type="password" className="in" autoComplete="new-password" autoFocus value={typed[k]} onChange={(e) => type(k, e.target.value)} />
    ) : (
      <div className="secret">
        <span>{d.secrets[k] ? 'Set. Its value is never shown.' : 'Not set.'}</span>
        <button className="btn" disabled={k === 'endpoint_credential' && !mode} onClick={() => type(k, '')}>
          {d.secrets[k] ? 'Replace' : 'Set'}
        </button>
      </div>
    )
  }

  function fields(d: Saved, r: Row, keys: string[], id: string, dim: boolean) {
    const hint = (k: string) => {
      if (k === 'model_review' || k === 'model_strong') return value('model_work') || 'as Work'
      if (k === 'effort_review' || k === 'effort_strong') return value('effort_work') || hints.effort_work
      return d.defaults[k] || hints[k]
    }
    const inputs = keys.map((k, i) => (
      <input
        key={k}
        id={i ? undefined : id}
        aria-label={i ? r.label + ' effort' : undefined}
        type="text"
        className={r.mono ? 'in mono' : 'in'}
        autoComplete="off"
        list={codex && d.chatgpt?.models?.length && roleKeys.has(k) && !i ? 'chatgpt-models' : undefined}
        spellCheck={r.mono ? false : undefined}
        disabled={dim}
        placeholder={dim ? undefined : hint(k)}
        value={dim ? was(k) : value(k)}
        onChange={(e) => type(k, e.target.value)}
      />
    ))
    return inputs.length > 1 ? <div className="pair">{inputs}</div> : inputs
  }

  function row(d: Saved, r: Row) {
    const keys = r.keys.filter((k) => k in (r.secret ? d.secrets : d.defaults))
    if (keys.length === 0) return null
    const id = 'set-' + keys[0]
    if (r.options) {
      return <Choice key={id} id={id} label={r.label} options={r.options} value={value(keys[0])} onChange={(v) => type(keys[0], v)} />
    }
    const dim = off(r)
    return (
      <div key={id} className={dim ? 'frow off' : 'frow'}>
        <label htmlFor={id}>{r.label}</label>
        {r.secret ? secret(d, keys[0], id) : fields(d, r, keys, id, dim)}
      </div>
    )
  }

  function body(d: Saved, s: Section) {
    const p = patch(s)
    const endpoint = s.id === 'endpoint'
    const credential = canKeepCredential(d, mode) || !!typed.endpoint_credential
    const mismatch = !codex && !!mode && d.secrets.endpoint_credential && !credential
    const ready = codex ? chat.ready : claudeReady(mode, credential, value('endpoint_url'), value('endpoint_auth_header'))
    const blocked = endpoint && (chat.busy || !!d.chatgpt?.attempt || mismatch || (p.secrets?.endpoint_credential && !ready) || (switching && (!ready || !value('model_work').trim())))
    return (
      <>
        {s.id !== 'models' && s.rows.map((r) => row(d, r))}
        {endpoint && (codex || d.chatgpt?.attempt) && (
          <>
            <ChatGPT {...chat} />
            <p className="note">To verify access, stop <code>cavu serve</code> and run <code>cavu doctor</code> on the server. The test counts toward model usage.</p>
          </>
        )}
        {endpoint && mismatch && <p className="note">Replace the credential with one for the selected mode.</p>}
        {switchingHere(s) && <p className="note">Each harness keeps its own models and efforts. Save to use this harness for new tasks.</p>}
        {(s.id === 'models' || switchingHere(s)) && (
          <>
            <div className="frow">
              <span />
              <div className="pair small">
                <span>Model</span>
                <span>Effort</span>
              </div>
            </div>
            {roles.map((r) => row(d, r))}
            <p className="note">Blank review and late fix fields use the work model and effort.</p>
          </>
        )}
        {s.notes?.map((n, i) => (
          <p key={i} className="note">
            {n}
          </p>
        ))}
        {refused[s.id] && (
          <p role="alert" className="note err">
            {refused[s.id]}
          </p>
        )}
        <button className="btn primary save" disabled={blocked || sending[s.id] || Object.keys(p).length === 0} onClick={() => void save(s, p)}>
          Save
        </button>
      </>
    )
  }

  const parts = [
    ...(saved
      ? sections(saved.defaults, codex, switching).map((s) => ({
          id: s.id,
          title: s.title,
          body: s.credentials ? <Credentials saved={saved} onSaved={updated} /> : body(saved, s),
        }))
      : []),
    {
      id: 'browser',
      title: 'This browser',
      body: (
        <>
          <Choice id="look-palette" label="Palette" options={palettes} value={look.palette} onChange={(palette) => setLook({ ...look, palette })} />
          <Choice id="look-theme" label="Theme" options={themes} value={look.theme} onChange={(theme) => setLook({ ...look, theme })} />
          <Notifications pushKey={saved?.push_key} />
          <p className="sub">Applied at once. It holds for this browser only.</p>
        </>
      ),
    },
  ]

  return (
    <div className="page set-page">
      <div className="col">
        <PageHead group="Instance" title="Settings" summary="Defaults for all projects. Each project can set its own limits." />
        {failed && (
          <p role="alert" className="note err">
            {failed}
          </p>
        )}
        {narrow ? (
          <div className="set">
            {parts.map((p, i) => (
              <details key={p.id} className="acc" open={i === 0}>
                <summary>{icons[p.id]}{p.title}</summary>
                <section>{p.body}</section>
              </details>
            ))}
          </div>
        ) : (
          <div className="set-grid">
            <nav className="set-nav" aria-label="Settings sections">
              {parts.map((p) => (
                <a key={p.id} href={'#' + p.id}>
                  {icons[p.id]}{p.title}
                </a>
              ))}
            </nav>
            <div className="set">
              {parts.map((p) => (
                <section key={p.id} id={p.id}>
                  <h2>{p.title}</h2>
                  {p.body}
                </section>
              ))}
            </div>
          </div>
        )}
      </div>
    </div>
  )
}
