import { useRef, useState } from 'react'
import type { ChatGPTAccount } from '../api/types.ts'
import Dialog from './Dialog.tsx'
import type { useChatGPT } from './useChatGPT.ts'
import './ChatGPT.css'

const status = {
  connected: 'Connected',
  disconnected: 'Disconnected',
  declined: 'Plan access declined',
  reconnect: 'Reconnect required',
}

function Remote() {
  return (
    <details className="remote">
      <summary>Remote server or callback unreachable?</summary>
      <ol>
        <li>Cancel any sign-in here and stop <code>cavu serve</code> on the server.</li>
        <li>On the computer with your browser, run <code>ssh -N -L 127.0.0.1:1455:127.0.0.1:1455 HOST</code>. Replace HOST with your server.</li>
        <li>In another terminal on the server, run <code>cavu codex login --port 1455</code>. Add <code>--new-account</code> to change accounts.</li>
        <li>Open the printed address on the computer running SSH. Once connected, close the tunnel, restart CAVU and reload this page.</li>
      </ol>
    </details>
  )
}

function Pending({ attempt, label, busy, send }: Pick<ReturnType<typeof useChatGPT>, 'busy' | 'send'> & {
  attempt: NonNullable<ChatGPTAccount['attempt']>
  label?: string
}) {
  const address = useRef<HTMLInputElement>(null)
  const [feedback, setFeedback] = useState('')

  async function copy() {
    if (!attempt.url) return
    try {
      await navigator.clipboard.writeText(attempt.url)
      setFeedback('Copied')
    } catch {
      address.current?.focus()
      address.current?.select()
      setFeedback('Copy the selected address manually.')
    }
  }

  return (
    <>
      {attempt.candidate ? (
        <p>Replace <bdi>{label}</bdi> with <strong><bdi>{attempt.candidate}</bdi></strong>? Tasks tied to the current connection cannot use the new one.</p>
      ) : attempt.url ? (
        <label>
          Open this private address in a separate tab on the CAVU machine. Approve plan use and return here.
          <input ref={address} className="in mono" aria-label="Private sign-in address" readOnly autoComplete="off" value={attempt.url} onClick={(e) => e.currentTarget.select()} />
        </label>
      ) : (
        <p>Checking the connection with ChatGPT…</p>
      )}
      <div className="buttons">
        {attempt.url && typeof navigator.clipboard?.writeText === 'function' && <button type="button" className="btn primary" onClick={() => void copy()}>Copy address</button>}
        {attempt.candidate && <button type="button" className="btn primary" disabled={busy} onClick={() => void send('confirm')}>Confirm switch</button>}
        <button type="button" className="btn" disabled={busy} onClick={() => void send('cancel')}>Cancel sign-in</button>
        <span>Expires at <time dateTime={attempt.expires_at}>{new Date(attempt.expires_at).toLocaleTimeString()}</time></span>
      </div>
      {attempt.url && <span aria-live="polite">{feedback}</span>}
    </>
  )
}

export default function ChatGPT({ account, send, failed, busy }: ReturnType<typeof useChatGPT>) {
  const [leaving, setLeaving] = useState(false)
  if (!account) return <p role="alert">Sign in to CAVU as the owner to manage ChatGPT.</p>
  const { state, label, attempt, models } = account
  const connected = state === 'connected'
  const error = failed || account.error

  return (
    <div className="chatgpt">
      <div role="status">
        <strong>ChatGPT</strong>
        <span className={connected && !attempt ? 'connected' : ''}>{attempt?.url ? 'Awaiting sign-in' : status[state]}</span>
        {label && <bdi>{label}</bdi>}
      </div>
      {attempt ? (
        <Pending key={attempt.id} attempt={attempt} label={label} busy={busy} send={send} />
      ) : (
        <>
          {state === 'declined' && <p>Sign in again and allow CAVU to use your ChatGPT plan.</p>}
          <div className="buttons">
            {connected ? (
              <button type="button" className="btn" disabled={busy} onClick={() => void send('models')}>Find models</button>
            ) : (
              <button type="button" className="btn primary" disabled={busy} onClick={() => void send('login')}>Continue with ChatGPT</button>
            )}
            {(account.registered || connected) && <button type="button" className="btn" disabled={busy} onClick={() => void send('switch')}>Switch account</button>}
            {connected && <button type="button" className="btn" disabled={busy} onClick={() => setLeaving(true)}>Disconnect</button>}
          </div>
          {models && (
            <>
              <datalist id="chatgpt-models">
                {models.map((m) => <option key={m.id} value={m.id} label={m.name} />)}
              </datalist>
              <p>{models.length ? 'Choose a suggested model or type its ID.' : 'No models returned. Enter a model ID manually.'}</p>
            </>
          )}
        </>
      )}
      {error && <p role="alert">{error}</p>}
      <p>Codex shares your ChatGPT plan allowance. In ChatGPT you can set app limits and optionally allow credit use.</p>
      <Remote />
      {leaving && (
        <Dialog title="Disconnect ChatGPT?" kind="warning" onClose={() => setLeaving(false)}>
          <p>Codex tasks need a connection to run. You can reconnect this account later.</p>
          <div className="acts">
            <button type="button" className="btn" onClick={() => setLeaving(false)}>Keep connected</button>
            <button type="button" className="btn danger" onClick={() => { setLeaving(false); void send('logout') }}>Disconnect</button>
          </div>
        </Dialog>
      )}
    </div>
  )
}
