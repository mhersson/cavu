import { useEffect, useState } from 'react'
import { Link, useNavigate } from 'react-router'
import { api } from '../../api/client.ts'
import { onReopen } from '../../api/stream.ts'
import type { Settings } from '../../api/types.ts'
import Segments from '../../components/Segments.tsx'
import { activeHarness, harnesses, harnessReady } from '../Settings/harness.ts'

export default function HarnessSwitch() {
  const navigate = useNavigate()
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
        (s) => { if (!signal.aborted) setSaved(s) },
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
    if (!harnessReady(saved, harness)) {
      navigate('/settings', { state: { harness } })
      return
    }
    setSending(true)
    setFailed('')
    try {
      setSaved(await api<Settings>('PATCH', '/settings', { settings: { harness } }))
    } catch (e) {
      setFailed(e instanceof Error ? e.message : String(e))
    } finally {
      setSending(false)
    }
  }

  if (saved === undefined) return null
  if (!saved) return <Link className="btn" to="/settings">Harness settings</Link>
  return (
    <div className="harness-switch" aria-busy={sending} title="Default harness for new tasks">
      <Segments label="Default harness for new tasks" options={harnesses} value={activeHarness(saved)} onChange={(v) => void select(v)} />
      {failed && <div role="alert">{failed} <Link to="/settings">Settings</Link></div>}
    </div>
  )
}
