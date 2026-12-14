import type { Needs } from '../api/types.ts'
import { SymbolIcon } from './icons.tsx'

const icons = { answer: 'talk', retry: 'warning', review: 'pull', take: 'diff', flagged: 'flag', screen: 'warning', '': 'clock' } as const

export function NeedIcon({ kind }: { kind: Needs }) {
  return <span className="need-icon"><SymbolIcon name={icons[kind]} /></span>
}
