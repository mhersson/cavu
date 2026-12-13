export function Brand() {
  return (
    <span className="brand">
      <svg aria-hidden="true" viewBox="0 0 32 32">
        <circle cx="16" cy="16" r="15" fill="currentColor" />
        <path d="M1 18h6l6-9 5 8 3-4 4 5h6M5 23h22" fill="none" stroke="var(--bg0)" strokeWidth="2.4" />
      </svg>
      CAVU
    </span>
  )
}

export function Horizon() {
  return (
    <svg className="horizon" aria-hidden="true" viewBox="0 0 540 96" preserveAspectRatio="xMaxYMax slice" fill="currentColor">
      <circle cx="329" cy="51" r="36" />
      <g fill="none" stroke="currentColor">
        <circle cx="329" cy="51" r="43" opacity=".45" strokeDasharray="1 4" />
        <path d="M142 55h62m-29-7h43m36-14h41m82 5h50m-30-6h10" opacity=".5" />
      </g>
      <path fill="var(--bg-dim)" d="M0 96l114-31 26 4 99-37 69 25 44-11 35 10 55-29 70 26 28-6v49Z" />
      <path opacity=".24" d="M0 96l114-31 26 4 99-37 69 25 44-11 35 10 55-29 70 26 28-6v49Z" />
      <path opacity=".52" d="M0 96l159-30 35 6 63-18 66 18 53-7 39-17 38 6 43-22 44 26v38Z" />
      <path d="M0 96l119-15 70 1 64-10 44 8 85-4 40-10 39 3 54-14 25 7v34H461l-62-13-182 3-63 10Z" />
      <path fill="var(--bg-dim)" d="M154 96l63-10 182-3 62 13Z" />
      <path d="M166 82l9-19h-3l6-16 6 16h-3l9 19m276-13 9-20h-3l7-17 6 17h-3l9 20m-2 0 7-16h-2l5-14 6 14h-2l7 16" />
      <path stroke="currentColor" d="M231 91h46m22-2h64m-14 4h48" />
    </svg>
  )
}
