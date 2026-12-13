import { Link } from 'react-router'
import { NewTaskForm } from '../../components/NewTaskDialog.tsx'
import PageHead from '../../components/PageHead.tsx'
import './NewTask.css'

export default function NewTask() {
  return (
    <div className="page">
      <PageHead group="Workspace" title="New task">
        <Link className="btn" to="/batches/new">
          New batch
        </Link>
      </PageHead>
      <NewTaskForm />
    </div>
  )
}
