import Segments from '../../components/Segments.tsx'

export default function Choice<T extends string>({ id, label, options, value, onChange }: {
  id: string
  label: string
  options: readonly (readonly [T, string])[]
  value: T
  onChange: (v: T) => void
}) {
  return (
    <div className="frow">
      <label id={id}>{label}</label>
      <Segments label={label} options={options} value={value} onChange={onChange} />
    </div>
  )
}
