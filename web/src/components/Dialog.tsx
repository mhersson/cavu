import { useEffect, useId, useRef, useState, type ReactNode } from 'react'
import { AddIcon, SymbolIcon } from './icons.tsx'
import './Dialog.css'

type Props = { title: string; kind?: 'add' | 'warning' | 'image'; onClose: () => void; className?: string; children: ReactNode }

const focusable = 'a[href], button:not(:disabled), input:not(:disabled), select:not(:disabled), textarea:not(:disabled), summary, [tabindex]:not([tabindex="-1"])'

// What Tab reaches in the dialog, in order: of a group of radios, only its checked one, else its first, as a browser does.
function tabbable(root: HTMLElement): HTMLElement[] {
  const all = [...root.querySelectorAll<HTMLElement>(focusable)].filter((el) => !el.closest('[hidden]'))
  const radio = (el: Element): el is HTMLInputElement => el instanceof HTMLInputElement && el.type === 'radio' && el.name !== ''
  return all.filter((el) => {
    if (!radio(el)) return true
    const group = all.filter((x) => radio(x) && x.name === el.name) as HTMLInputElement[]
    return el === (group.find((x) => x.checked) ?? group[0])
  })
}

// The scrim ignores clicks: a stray one must not lose a typed task. The page behind stays in the DOM, so the dialog takes
// the focus, keeps Tab inside it and gives the focus back to what had it when it closes.
export default function Dialog({ title, kind = 'add', onClose, className, children }: Props) {
  const titleId = useId()
  const box = useRef<HTMLDivElement>(null)
  // Read as the dialog first renders, before a field in it takes the focus.
  const [opener] = useState(() => document.activeElement)

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose()
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [onClose])

  useEffect(() => {
    const el = box.current
    if (!el) return
    if (!el.contains(document.activeElement)) el.focus()
    const onTab = (e: KeyboardEvent) => {
      if (e.key !== 'Tab') return
      const order = tabbable(el)
      const at = document.activeElement
      const wrap = (to: HTMLElement | undefined) => {
        e.preventDefault()
        ;(to ?? el).focus()
      }
      if (!at || at === el || !el.contains(at)) wrap(e.shiftKey ? order.at(-1) : order[0])
      else if (e.shiftKey && at === order[0]) wrap(order.at(-1))
      else if (!e.shiftKey && at === order.at(-1)) wrap(order[0])
    }
    // A move the order did not foresee, such as Tab out of a group of radios, is brought back.
    const onFocus = (e: FocusEvent) => {
      if (e.target instanceof Node && !el.contains(e.target)) (tabbable(el)[0] ?? el).focus()
    }
    document.addEventListener('keydown', onTab)
    document.addEventListener('focusin', onFocus)
    return () => {
      document.removeEventListener('keydown', onTab)
      document.removeEventListener('focusin', onFocus)
      // Another dialog that opened in its place keeps the focus it took.
      const now = document.activeElement
      if (opener instanceof HTMLElement && opener.isConnected && (!now || now === document.body || el.contains(now))) opener.focus()
    }
  }, [opener])

  return (
    <div className="scrim">
      <div ref={box} tabIndex={-1} className={className ? `dialog ${className}` : 'dialog'} role="dialog" aria-modal="true" aria-labelledby={titleId}>
        <h2 id={titleId}>
          {kind !== 'image' && (kind === 'warning' ? <SymbolIcon name="warning" /> : <AddIcon />)}
          {title}
        </h2>
        {children}
      </div>
    </div>
  )
}
