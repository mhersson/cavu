import type { Batch, Task } from '../api/types.ts'

type Usage = Task | Batch

const amount = (usd: number) => usd > 0 && usd < 0.01 ? '<$0.01' : '$' + usd.toFixed(2)

export function EstimateSummary({ view }: { view: Usage }) {
  if (view.cost_unavailable) return 'Cost unavailable'
  const dollars = amount(view.cost_estimate_usd)
  return dollars + (view.cost_missing_sessions ? ' partial estimate' : ' estimated')
}

export function Estimate({ view }: { view: Usage }) {
  return (
    <>
      <dt>{view.cost_missing_sessions && !view.cost_unavailable ? 'Subtotal' : 'Estimate'}</dt>
      <dd>
        {view.cost_unavailable ? 'Unavailable' : (
          <>{amount(view.cost_estimate_usd)} <span className="small">at list prices</span></>
        )}
      </dd>
    </>
  )
}

export function MissingCost({ view }: { view: Usage }) {
  const n = view.cost_missing_sessions
  if (!n) return null
  return <p className="small">No cost estimate for {n} {n === 1 ? 'session' : 'sessions'}.</p>
}
