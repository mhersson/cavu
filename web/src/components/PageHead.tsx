import type { ReactNode } from 'react'
import { Horizon } from './Horizon.tsx'

type Props = { title: string; group?: string; children?: ReactNode; summary?: ReactNode }

export default function PageHead({ title, group, children, summary }: Props) {
  return (
    <header className="page-head">
      <div className="page-heading">
        <div>
          {group && <div className="eyebrow">{group}</div>}
          <h1>{title}</h1>
        </div>
        {group && <Horizon />}
      </div>
      {(summary || children) && (
        <div className="page-actions">
          {summary && <p className="sub">{summary}</p>}
          {children}
        </div>
      )}
    </header>
  )
}
