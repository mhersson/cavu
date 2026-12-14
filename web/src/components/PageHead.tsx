import type { ReactNode } from 'react'
import { Horizon } from './Horizon.tsx'

type Props = { title: string; group?: ReactNode; children?: ReactNode; summary?: ReactNode; meta?: ReactNode }

export default function PageHead({ title, group, children, summary, meta }: Props) {
  const actions = children && <div className="page-actions">{children}</div>
  return (
    <header className="page-head">
      <div className="sky-head">
        <Horizon />
        <div className="page-heading">
          {group && <div className={meta ? 'eyebrow crumb' : 'eyebrow'}>{group}</div>}
          <h1>{title}</h1>
          {summary && <div className="sub">{summary}</div>}
        </div>
        {!meta && actions}
      </div>
      {meta && (
        <div className="task-toolbar">
          <div className="task-meta">{meta}</div>
          {actions}
        </div>
      )}
    </header>
  )
}
