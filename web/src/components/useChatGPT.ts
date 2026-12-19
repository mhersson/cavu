import { useEffect, useEffectEvent, useRef, useState } from 'react'
import { api } from '../api/client.ts'
import type { ChatGPTAccount, Settings } from '../api/types.ts'

type Action = 'login' | 'switch' | 'confirm' | 'cancel' | 'logout' | 'models'

const line = (e: unknown) => (e instanceof Error ? e.message : String(e))

// Account actions never submit the surrounding form or replace its draft with the settings returned.
export function useChatGPT(account: ChatGPTAccount | undefined, onChange: (next: ChatGPTAccount) => void) {
  const [busy, setBusy] = useState(false)
  const [failed, setFailed] = useState('')
  const active = useRef<AbortController | null>(null)
  const id = account?.attempt?.id

  useEffect(() => () => active.current?.abort(), [])

  const update = useEffectEvent(onChange)
  const stop = useEffectEvent((error: string) => {
    if (account) onChange({ ...account, attempt: undefined, error })
  })

  useEffect(() => {
    if (!id || busy) return
    const controller = new AbortController()
    active.current = controller
    const { signal } = controller
    let timer: number
    let reads = 0
    // The server owns expiry. A browser clock can differ from the server's.
    const deadline = window.setTimeout(() => {
      controller.abort()
      stop('Sign-in is taking too long. Reload to check the connection.')
    }, 7 * 60_000)

    async function poll() {
      try {
        const { chatgpt } = await api<Settings>('GET', '/settings', undefined, { signal })
        if (signal.aborted) return
        if (!chatgpt || (chatgpt.attempt && chatgpt.attempt.id !== id)) {
          stop('Sign-in changed in another tab. Reload to see the current connection.')
          return
        }
        setFailed('')
        update(chatgpt)
        if (!chatgpt.attempt) return
      } catch (e) {
        if (signal.aborted) return
        setFailed(line(e))
      }
      if (++reads >= 210) stop('Sign-in is taking too long. Reload to check the connection.')
      else timer = window.setTimeout(poll, 2000)
    }

    timer = window.setTimeout(poll, 2000)
    return () => {
      controller.abort()
      window.clearTimeout(timer)
      window.clearTimeout(deadline)
    }
  }, [id, busy])

  async function send(action: Action) {
    active.current?.abort()
    const controller = new AbortController()
    active.current = controller
    const attempt = action === 'cancel' || action === 'confirm' ? id : undefined
    setBusy(true)
    setFailed('')
    try {
      const reply = await api<Settings>('PATCH', '/settings', { chatgpt: { action, attempt } }, { signal: controller.signal })
      if (controller.signal.aborted) return
      if (reply.chatgpt) onChange(reply.chatgpt)
      else setFailed('Sign in to CAVU as the owner to manage ChatGPT.')
    } catch (e) {
      if (!controller.signal.aborted) setFailed(line(e))
    } finally {
      if (!controller.signal.aborted) setBusy(false)
    }
  }

  return { account, send, failed, busy, ready: account?.state === 'connected' && !id && !busy }
}
