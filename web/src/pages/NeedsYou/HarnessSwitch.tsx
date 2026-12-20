import { useEffect, useState } from 'react'
import { Link } from 'react-router'
import { api } from '../../api/client.ts'
import { onReopen } from '../../api/stream.ts'
import type { Settings } from '../../api/types.ts'
import Segments from '../../components/Segments.tsx'
import { activeHarness, harnesses, harnessReady } from '../Settings/harness.ts'

export default function HarnessSwitch() {
  const [saved, setSaved] = useState<Settings | null>()
  const [sending, setSending] = useState(false)
  const [failed, setFailed] = useState('')

  useEffect(() => {
    if (sending) return
    let reading: AbortController | undefined
    function read() {
      reading?.abort()
      reading = new AbortController()
      const { signal } = reading
      api<Settings>('GET', '/settings', undefined, { signal }).then(
        (s) => {
          if (signal.aborted) return
          setSaved(s)
          setFailed('')
        },
        () => { if (!signal.aborted) setSaved(null) },
      )
    }
    if (saved === undefined) read()
    const unsubscribe = onReopen(read)
    window.addEventListener('focus', read)
    return () => {
      reading?.abort()
      unsubscribe()
      window.removeEventListener('focus', read)
    }
  }, [saved, sending])

  async function select(harness: string) {
    if (!saved || sending || harness === activeHarness(saved)) return
    setSending(true)
    setFailed('')
    try {
      setSaved(await api<Settings>('PATCH', '/settings', { settings: { harness } }))
    } catch (e) {
      // The server may have committed the switch before the response was lost.
      const next = await api<Settings>('GET', '/settings').catch(() => null)
      setSaved(next)
      if (!next || activeHarness(next) !== harness) setFailed(e instanceof Error ? e.message : String(e))
    } finally {
      setSending(false)
    }
  }

  const ready = saved && harnesses.every(([id]) => harnessReady(saved, id))
  if (!ready && !failed) return null
  return (
    <div className="harness-switch" aria-busy={sending} title="Default harness for new tasks">
      {ready && <Segments label="Default harness for new tasks" options={harnesses} value={activeHarness(saved)} onChange={(v) => void select(v)} />}
      {failed && <div role="alert">{failed} <Link to="/settings">Settings</Link></div>}
    </div>
  )
}
