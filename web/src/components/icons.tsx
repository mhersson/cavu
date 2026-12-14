import type { ReactNode } from 'react'

// A line icon on a 16 unit grid, drawn in the colour of its text.
export function Icon({ children }: { children: ReactNode }) {
  return (
    <svg className="ic" viewBox="0 0 16 16" aria-hidden="true">
      {children}
    </svg>
  )
}

export const AttachIcon = () => (
  <Icon>
    <path d="m13 7.5-5.2 5.2a3 3 0 0 1-4.3-4.3L9 2.9a2 2 0 0 1 2.9 2.9l-5.4 5.4a1 1 0 0 1-1.4-1.4L10 4.9" />
  </Icon>
)

export const CameraIcon = () => (
  <Icon>
    <path d="M2 5.5h2.6L6 3.5h4l1.4 2H14V13H2z" />
    <circle cx="8" cy="9" r="2.3" />
  </Icon>
)

export const DownloadIcon = () => (
  <Icon>
    <path d="M8 2.5v8M4.8 7.5 8 10.7l3.2-3.2M3 13.5h10" />
  </Icon>
)

export const XIcon = () => (
  <Icon>
    <path d="m4.5 4.5 7 7M11.5 4.5l-7 7" />
  </Icon>
)

export const InboxIcon = () => (
  <Icon>
    <path d="M2 9.5 4 3h8l2 6.5V13H2z" />
    <path d="M2 9.5h3.5l1 1.5h3l1-1.5H14" />
  </Icon>
)

export const StatusIcon = () => (
  <Icon>
    <path d="M1.5 8h3l2-5 3 10 2-5h3" />
  </Icon>
)

export const AddIcon = () => (
  <Icon>
    <path d="M8 3v10M3 8h10" />
  </Icon>
)

export const ProjectsIcon = () => (
  <Icon>
    <path d="M2 4h4l1.3 1.6H14V12.5H2z" />
  </Icon>
)

export const MoreIcon = () => (
  <Icon>
    <circle cx="3.5" cy="8" r=".6" />
    <circle cx="8" cy="8" r=".6" />
    <circle cx="12.5" cy="8" r=".6" />
  </Icon>
)

export const GripIcon = () => (
  <Icon>
    <circle cx="6" cy="3.5" r=".6" />
    <circle cx="10" cy="3.5" r=".6" />
    <circle cx="6" cy="8" r=".6" />
    <circle cx="10" cy="8" r=".6" />
    <circle cx="6" cy="12.5" r=".6" />
    <circle cx="10" cy="12.5" r=".6" />
  </Icon>
)

export const PencilIcon = () => (
  <Icon>
    <path d="M10.5 2.5 13.5 5.5 5.5 13.5H2.5v-3zM8.5 4.5l3 3" />
  </Icon>
)

export const LockIcon = () => (
  <Icon>
    <rect x="3.5" y="7" width="9" height="6.5" rx="1" />
    <path d="M5.5 7V5a2.5 2.5 0 0 1 5 0v2" />
  </Icon>
)

// A batch.
export const ListIcon = () => (
  <Icon>
    <path d="M6.5 4H14M6.5 8H14M6.5 12H14M2.2 3.2h1.6v1.6H2.2zm0 4h1.6v1.6H2.2zm0 4h1.6v1.6H2.2z" />
  </Icon>
)

// GitHub's mark, filled, for a task imported from an issue.
export const GitHubIcon = ({ label }: { label?: string }) => (
  <svg className="ic gh" viewBox="0 0 16 16" role={label ? 'img' : undefined} aria-label={label} aria-hidden={label ? undefined : true}>
    <path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.013 8.013 0 0 0 16 8c0-4.42-3.58-8-8-8z" />
  </svg>
)

const symbols = {
  pull: <path d="M4 5v6m0-6a1.6 1.6 0 1 0-.01 0M4 11a1.6 1.6 0 1 0 .01 0M12 11a1.6 1.6 0 1 0 .01 0M12 11V7a3 3 0 0 0-3-3H7.5l2-2m-2 2 2 2" />,
  check: <path d="m3 8 3 3 7-7" />,
  clock: <><circle cx="8" cy="8" r="6" /><path d="M8 4.5V8l2.5 1.5" /></>,
  turns: <path d="M2 7V5a1 1 0 0 1 1-1h10m-2-2 2 2-2 2m3 3v2a1 1 0 0 1-1 1H3m2-2-2 2 2 2" />,
  spend: <path d="M2 4a6 2 0 1 0 12 0 6 2 0 1 0-12 0v8a6 2 0 0 0 12 0V4m-12 4a6 2 0 0 0 12 0" />,
  diff: <path d="M3 2h7l3 3v9H3zM6 6.5h4M8 4.5v4M6 11h4" />,
  review: <><path d="M1 8q7-11 14 0Q8 19 1 8Z" /><circle cx="8" cy="8" r="2" /></>,
  talk: <path d="M2 3h12v9H7l-4 2v-2H2zM5 6.5h6M5 9h3" />,
  warning: <path d="m8 1 7 13H1zm0 5v3m0 2.3v.2" />,
  open: <path d="M6 3H2v11h11v-4M7 9l7-7m-5 0h5v5" />,
  play: <path d="M4 2v12l9-6z" />,
  code: <path d="m5 4-4 4 4 4m6-8 4 4-4 4M9.5 2l-3 12" />,
  box: <path d="m8 1 6 3.5v7L8 15l-6-3.5v-7zM2 4.5 8 8l6-3.5M8 8v7" />,
  terminal: <path d="m2.5 4 4 4-4 4M8 12h5" />,
  flag: <path d="M3 14V2c4-3 6 3 10 0v7c-4 3-6-3-10 0" />,
  settings: <path d="M2 4h3m3 0h6M2 12h6m3 0h3M8 4a1.5 1.5 0 1 1-3 0 1.5 1.5 0 1 1 3 0m3 8a1.5 1.5 0 1 1-3 0 1.5 1.5 0 1 1 3 0" />,
  screen: <path d="M1.5 2.5h13v9h-13zM8 12v2m-3 0h6" />,
  branch: <path d="M4 5v6M4 5a1.5 1.5 0 1 0-.01 0M4 11a1.5 1.5 0 1 0 .01 0M12 5a1.5 1.5 0 1 0-.01 0M12 5c0 5-6 2-8 6" />,
}

export function SymbolIcon({ name }: { name: keyof typeof symbols }) {
  return <Icon>{symbols[name]}</Icon>
}
