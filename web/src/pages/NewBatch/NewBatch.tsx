import { useNavigate } from 'react-router'
import { NewBatchForm } from '../../components/NewBatchDialog.tsx'
import PageHead from '../../components/PageHead.tsx'
import './NewBatch.css'

export default function NewBatch() {
  const navigate = useNavigate()
  return (
    <div className="page">
      <PageHead group="Workspace" title="New batch" />
      <NewBatchForm onNewTask={() => navigate('/new')} />
    </div>
  )
}
