import { useId } from 'react'

export function Brand() {
  return (
    <span className="brand">
      <img src="/icon.svg" alt="" aria-hidden="true" />
      CAVU
    </span>
  )
}

// Each contour is a slice of the same relief, moving toward the foreground.
// Compute the paths once, independently of the live job stream.
const contours = Array.from({ length: 30 }, (_, i) => {
  const y = 69 + i * 5
  return `M-30 ${y + 12} C145 ${y + 96} ${155 + i * 5} ${y - 106} ${298 + i * 6} ${y + 7}` +
    ` S${555 + i * 3} ${y + 28} ${669 + i * 5} ${y - 21} S909 ${y + 114} 1130 ${y - 20}`
})

export function Horizon() {
  const id = useId()
  const paint = (name: string) => `url(#${id}-${name})`
  const ref = (name: string) => '#' + id + '-' + name
  return (
    <svg aria-hidden="true" className="horizon" viewBox="0 0 900 200" fill="none">
      <defs>
        <linearGradient id={id + '-field'}>
          <stop stopColor="var(--sky-middle)" />
          <stop offset=".65" stopColor="var(--map-base)" />
          <stop offset="1" stopColor="var(--map-edge)" />
        </linearGradient>
        <radialGradient id={id + '-aura'}>
          <stop stopColor="var(--signal)" stopOpacity=".88" />
          <stop offset=".24" stopColor="var(--signal)" stopOpacity=".38" />
          <stop offset="1" stopColor="var(--signal)" stopOpacity="0" />
        </radialGradient>
        <linearGradient id={id + '-mesh'} x2="0" y2="200" gradientUnits="userSpaceOnUse">
          <stop stopColor="var(--signal)" />
          <stop offset=".6" stopColor="var(--mesh)" />
          <stop offset="1" stopColor="var(--mesh)" stopOpacity=".28" />
        </linearGradient>
        <linearGradient id={id + '-beam'} x2="0" y2="1">
          <stop stopColor="var(--signal)" stopOpacity="0" />
          <stop offset=".67" stopColor="var(--signal)" stopOpacity=".48" />
          <stop offset="1" stopColor="var(--signal)" stopOpacity=".1" />
        </linearGradient>
        <pattern id={id + '-grid'} width="48" height="48" patternUnits="userSpaceOnUse">
          <path stroke="var(--mesh)" strokeOpacity=".13" d="M0 48V0H48" />
          <path stroke="var(--mesh)" strokeWidth="1.5" strokeOpacity=".45" d="M23 24h2" />
        </pattern>
        <g id={id + '-node'}>
          <circle r="24" fill={paint('aura')} />
          <circle r="8" fill="var(--map-base)" stroke="var(--signal)" strokeWidth="1.5" />
          <circle r="4" fill="white" />
        </g>
        <g id={id + '-routes'}>
          <path d="M-20 155C125 165 175 88 279 102S430 163 546 86C604 51 634 14 691 43S850 144 1090 32" />
          <path d="M-5 58Q225 34 351 66C438 88 471 114 546 86S640 113 715 160Q826 218 1100 67" />
          <path d="M134 224Q255 135 382 161T546 86Q577 17 676 -9" />
        </g>
      </defs>
      <path fill={paint('field')} d="M0 0h900v200H0z" />
      <path fill={paint('grid')} d="M0 0h900v200H0z" />
      <g className="signal-map">
        <ellipse cx="546" cy="102" rx="340" ry="160" fill={paint('aura')} opacity=".32" />
        <g stroke={paint('mesh')}>
          {contours.map((d, i) => (
            <path key={i} d={d} strokeOpacity={i % 5 ? '.65' : '.43'}
              strokeDasharray={i % 5 ? '.1 6' : undefined} strokeLinecap="round" strokeWidth={i % 5 ? '1.7' : '1'} />
          ))}
        </g>
        <path d="M119 84L279 102 351 66 382 161 546 86 691 43 715 160 874 111"
          stroke="var(--mesh)" strokeOpacity=".5" strokeDasharray="3 5" />
        <path d="M518 0h56l-17 133h-22z" fill={paint('beam')} opacity=".68" />
        <g stroke="var(--signal)" strokeLinecap="round">
          <use href={ref('routes')} strokeWidth="10" opacity=".08" />
          <use href={ref('routes')} strokeWidth="4" opacity=".22" />
          <use href={ref('routes')} strokeWidth="1.5" />
        </g>
        <use href={ref('routes')} stroke="white" strokeLinecap="round" strokeWidth="2.6"
          strokeDasharray="1 7 1 7 19 138" strokeDashoffset="-108" />
        <g stroke="var(--signal)">
          <path d="M305 90h7m-3.5-3.5v7m52.5 17.5h7m-3.5-3.5v7M694 106h7m-3.5-3.5v7" />
          <path d="M222 55h7m-3.5-3.5v7M440 32h7m-3.5-3.5v7M620 166h7m-3.5-3.5v7m158-143h7m-3.5-3.5v7" opacity=".72" />
          <path d="M279 102v47M351 66v34M382 161v28M691 43v39M715 160v26" opacity=".6" />
          <path d="M546 4V165" strokeDasharray="3 5" />
          <path d="M505 86h8m66 0h8m-41-41v8m0 66v8" strokeWidth="2" />
          <ellipse cx="546" cy="133" rx="95" ry="31" opacity=".44" />
          <ellipse cx="546" cy="133" rx="69" ry="22" strokeWidth="2.4" strokeDasharray="1 5" />
          <ellipse cx="546" cy="133" rx="41" ry="13" fill="var(--signal)" fillOpacity=".16" />
          <path d="M546 86v47" strokeWidth="2" />
          <circle cx="546" cy="86" r="45" strokeDasharray="1.5 4.4" opacity=".84" />
          <circle cx="546" cy="86" r="31" strokeWidth="2" strokeDasharray="20 7 3 7 3 8.7" />
        </g>
        <use href={ref('node')} x="279" y="102" />
        <use href={ref('node')} x="351" y="66" />
        <use href={ref('node')} x="382" y="161" />
        <use href={ref('node')} x="691" y="43" />
        <use href={ref('node')} x="715" y="160" />
        <circle cx="546" cy="86" r="82" fill={paint('aura')} />
        <circle cx="546" cy="86" r="19" stroke="white" strokeWidth="2" />
        <circle cx="546" cy="86" r="10" fill="white" />
        <ellipse cx="546" cy="133" rx="9" ry="3" fill="white" />
      </g>
    </svg>
  )
}
