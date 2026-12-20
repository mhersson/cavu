// The JSON shapes of docs/api.md, field for field.

export type Status =
  | 'draft'
  | 'queued'
  | 'running'
  | 'blocked'
  | 'in_review'
  | 'done'
  | 'cancelled'

export type StopReason =
  | 'question'
  | 'environment'
  | 'verify_failed'
  | 'budget'
  | 'timeout'
  | 'no_change'
  | 'agent_error'
  | 'usage_limit'
  | 'endpoint'
  | 'sandbox'
  | 'cancelled'
  | 'dependency'
  | 'images'
  | 'push_rejected'
  | 'ci_failed'
  | 'ci_timeout'
  | 'no_checks'
  | 'conflict'
  | 'taken_over'
  | 'changes_requested'

export type Stop = {
  reason: StopReason
  explanation: string
  action: 'answer' | 'retry' | 'none'
  resets_at: string | null
  next_check?: string
}

// How a task needs a person, as the server says: "" when it does not.
// 'flagged' and 'screen' are an imported issue's: its screen flagged it, or its screens gave no verdict too often.
export type Needs = '' | 'answer' | 'retry' | 'review' | 'take' | 'flagged' | 'screen'

// The GitHub issue a task was imported from, and where its screen stands. Only a passed or approved one may start.
export type Issue = {
  number: number
  url: string
  screen: 'screening' | 'passed' | 'flagged' | 'approved' | 'dismissed'
  screening: boolean
  trigger: string
  failures: number
  failure: string
}

export type Question = { question: string; suggested_answer: string }

export type Finding = {
  severity: 'critical' | 'important' | 'minor'
  where: string
  what: string
  why: string
}

export type Review = { rounds: number; failed: string; open: Finding[]; minor: Finding[] }

export type PullRequest = {
  number: number
  url: string
  branch: string
  head: string
  state: 'open' | 'merged' | 'closed'
  checks: '' | 'none' | 'pending' | 'passed' | 'failed'
  failed_checks: string[]
  ready: boolean
}

export type Change = {
  head_commit: string
  files_changed: number
  diff_stat: string[]
  flagged: { workflows: string[]; instructions: string[]; large: string[] }
}

export type Agent = {
  harness: 'codex' | 'claude-code'
  model: string
  effort?: string
  model_review: string
  effort_review?: string
  model_strong: string
  effort_strong?: string
}

export type Usage = {
  source: 'proxy' | 'agent' | 'subscription'
  model: string
  input: number
  output: number
  cache_read: number
  cache_write: number
  cost_estimate_usd: number
}

export type Budget = {
  turns: number
  max_turns: number
  minutes: number
  max_minutes: number
  usd?: number
  max_usd?: number
  day_usd?: number
  max_day_usd?: number
}

// An image attached to a task; GET /api/tasks/{id}/images/{image} serves it.
export type Image = { id: number; name: string; type: string; size: number }

export type Task = {
  id: number
  project: string
  title: string
  body: string
  requester: 'cli' | 'api' | 'mcp' | 'github'
  created_at: string
  status: Status
  restore?: 'available' | 'pending'
  last_event_id?: number
  needs_you: boolean
  needs: Needs
  needs_you_since: string | null
  waiting: string
  waiting_until: string | null
  dependencies: { id: number; status: Status }[]
  stop: Stop | null
  questions: Question[]
  review: Review | null
  pull_request: PullRequest | null
  change: Change | null
  agent?: Agent
  turns: number
  duration_ms: number
  cost_estimate_usd: number
  cost_missing_sessions: number
  cost_unavailable?: boolean
  usage: Usage[]
  budget: Budget
  images: Image[]
  batch: BatchPlace | null
  issue: Issue | null
}

// A task's place in its batch.
export type BatchPlace = { id: number; name: string; position: number; size: number }

// An item of GET /api/tasks: some of the task's fields.
export type Row = {
  id: number
  project: string
  title: string
  status: Status
  needs_you: boolean
  needs: Needs
  needs_you_since: string | null
  stop_reason: StopReason | ''
  waiting: string
  waiting_until: string | null
  pull_request_ready: boolean
  created_at: string
  batch: BatchPlace | null
  // The body's first non-empty line, at most 160 characters.
  excerpt: string
  image_count: number
  // The ids of the tasks it depends on.
  depends_on: number[]
  issue: Issue | null
}

// One per task of a batch, in order. 'waiting' is a draft whose turn has not come in a started batch.
export type BatchMark = 'verified' | 'waiting' | Status

// An item of GET /api/batches.
export type BatchRow = {
  id: number
  project: string
  name: string
  status: Status
  version: number
  size: number
  verified: number
  marks: BatchMark[]
  needs_you: boolean
  needs: Needs
  needs_you_since: string | null
  // The task the item is on, its place in the batch from 1, and the reason of its open stop.
  needs_task: number | null
  needs_position: number | null
  stop_reason: StopReason | ''
  // The batch's tasks in order.
  task_ids: number[]
  waiting: string
  pull_request_ready: boolean
  created_at: string
  started_at: string | null
}

// GET /api/batches/{id}: the pull request is the batch's.
export type Batch = BatchRow & {
  tasks: (Row & { mark: BatchMark; duration_ms: number; agent?: Agent; tokens?: number; turns?: number })[]
  complete: boolean
  pull_request: PullRequest | null
  branch: string
  can: { edit: boolean; rename: boolean; start: boolean; skip: boolean; finish: boolean; cancel: boolean; delete: boolean }
  duration_ms: number
  cost_estimate_usd: number
  cost_missing_sessions: number
  cost_unavailable?: boolean
}

export type TaskEvent = {
  id: number
  task_id: number
  run_id: number | null
  at: string
  type: string
  actor: 'user' | 'engine' | 'runner' | 'agent'
  payload: unknown
  text: string
}

// The payload fields a client may rely on, of the types a screen reads.
export type VerifyEnded = {
  result: 'passed' | 'failed' | 'timeout' | 'waived'
  command: string
  exit_code: number
  output: string
  duration_ms: number
}

export type PrepareFailed = { step: 'clone' | 'toolchain' | 'setup' | 'baseline'; output: string }

export type SessionEnded = { summary: string; assumptions: string[] | null; where_to_look?: string[] }

export type Project = {
  id: number
  name: string
  repo_url: string
  base_branch: string
  setup_command: string
  verify_command: string
  verify_waived: boolean
  tool_overrides: Record<string, string>
  egress_hosts: string[]
  env: Record<string, string>
  secret_vars: string[]
  switches: Record<string, boolean>
  caps: Record<string, string>
  no_ci: boolean
  ignored_checks: string[]
  review_bots: string[]
  forge_credential: string
  import_issues: boolean
  import_since: string | null
  issue_images: boolean
  // The error of the newest look for new issues, and when it was first met: '' and null once a look answers.
  import_fault: string
  import_fault_at: string | null
  runnable: boolean
  baseline: { commit: string; passed: boolean; at: string; output: string } | null
  check: {
    requested_at: string | null
    started_at: string | null
    tools: string[]
    ignored_tools: string[]
    // The package.json files, by path from the repository's root, that made the check install Node: at most five, the shallowest first.
    node_manifests: string[]
    failed_step: string
    verify_suggestion: string
    fault: string
    commit: string
    output: string
  }
}

export type ChatGPTAccount = {
  state: 'disconnected' | 'connected' | 'declined' | 'reconnect'
  label?: string
  registered?: boolean
  attempt?: { id: string; url?: string; expires_at: string; candidate?: string }
  error?: string
  models?: { id: string; name: string }[]
}

export type Settings = {
  chatgpt?: ChatGPTAccount
  other_models?: Record<string, string>
  claude_endpoint_mode?: 'key' | 'subscription'
  endpoint_credential_mode?: 'key' | 'subscription' | ''
  settings: Record<string, string | Record<string, unknown>>
  secrets: Record<string, boolean>
  defaults: Record<string, string>
  switches: Record<string, boolean>
  forge_credentials: { name: string; kind: 'token' | 'app'; app_id?: number }[]
  push_key: string
  image_max_bytes: number
}
