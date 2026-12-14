import type { KeyboardEvent } from 'react'

type Props<T extends string> = {
  label: string
  options: readonly (readonly [T, string])[]
  value: T
  onChange: (value: T) => void
}

export default function Segments<T extends string>({ label, options, value, onChange }: Props<T>) {
  const selected = options.findIndex(([v]) => v === value)

  function move(e: KeyboardEvent<HTMLButtonElement>, i: number) {
    const step = { ArrowRight: 1, ArrowDown: 1, ArrowLeft: -1, ArrowUp: -1 }[e.key]
    if (!step) return
    e.preventDefault()
    const next = (i + step + options.length) % options.length
    const button = e.currentTarget.parentElement?.children[next]
    if (button instanceof HTMLButtonElement) {
      button.focus()
      button.click()
    }
  }

  return (
    <div className="seg" role="radiogroup" aria-label={label}>
      {options.map(([v, text], i) => (
        <button
          key={v}
          type="button"
          role="radio"
          aria-checked={i === selected}
          tabIndex={i === Math.max(0, selected) ? 0 : -1}
          className={i === selected ? 'on' : ''}
          onClick={() => onChange(v)}
          onKeyDown={(e) => move(e, i)}
        >
          {text}
        </button>
      ))}
    </div>
  )
}
