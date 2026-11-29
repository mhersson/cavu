import type { ReactNode } from 'react'
import type { BatchMark } from '../api/types.ts'
import './StatusMark.css'

export default function StatusMark({ status, children }: { status: BatchMark; children?: ReactNode }) {
  return <span className={'st ' + status}>{children}<span>{status.replace('_', ' ')}</span></span>
}

// A batch's tasks as small squares in order, each in its mark's colour; the words beside it say the same.
export function Marks({ marks }: { marks: BatchMark[] }) {
  return <span className="marks" aria-hidden="true">{marks.map((m, i) => <i key={i} className={m} />)}</span>
}
