import { Brand } from './Horizon.tsx'
import { Icon, InboxIcon, ProjectsIcon, StatusIcon } from './icons.tsx'
import { NavLink } from 'react-router'
import { useSignOut } from './useSignOut.ts'
import './Nav.css'

type Props = { count: number; live: boolean; version: string }

const item = ({ isActive }: { isActive: boolean }) => 'nav-item' + (isActive ? ' on' : '')

export default function Nav({ count, live, version }: Props) {
  const signOut = useSignOut()
  return (
    <nav className="nav">
      <Brand />
      <NavLink to="/" end className={item}>
        <InboxIcon />
        Needs you
        {count > 0 && <span className="count">{count}</span>}
      </NavLink>
      <NavLink to="/board" className={item}>
        <StatusIcon />
        Board
      </NavLink>
      <NavLink to="/projects" className={item}>
        <ProjectsIcon />
        Projects
      </NavLink>
      <NavLink to="/settings" className={item}>
        <Icon>
          <path d="M2 5h3m3 0h6M2 11h6m3 0h3" />
          <circle cx="6.5" cy="5" r="1.5" />
          <circle cx="9.5" cy="11" r="1.5" />
        </Icon>
        Settings
      </NavLink>
      <div className="nav-foot">
        <span className="live" role="status" data-live={live}>
          {live ? 'live' : 'offline'}
        </span>
        <span className="version">{version}</span>
        <button className="btn link signout" onClick={() => void signOut()}>
          <Icon><path d="M7 2H2v12h5m-1-6h8m-3-3 3 3-3 3" /></Icon>
          Sign out
        </button>
      </div>
    </nav>
  )
}
