### {{.Position}}. {{.TaskTitle}} (task {{.TaskID}})
{{- with .Flagged}}
{{- if or .Workflows .Instructions .Large}}

Read these first:
{{range .Workflows}}
- `{{.}}` is a CI workflow.
{{- end}}
{{- range .Instructions}}
- `{{.}}` holds instructions to coding agents.
{{- end}}
{{- range .Large}}
- `{{.}}` is a file over 1 MiB that the change adds.
{{- end}}
{{- end}}
{{- end}}

{{with .Summary}}{{.}}{{else}}The agent gave no summary of its change.{{end}}

{{if .VerifyWaived -}}
- Verify did not run: the project waives its verify command.
{{- else -}}
- Verify passed: CAVU ran `{{.VerifyCommand}}` on this change.
{{- end}}
{{- if .ReadinessOff}}
- No readiness turn ran: the project turns it off.
{{- end}}
{{- if .ReviewOff}}
- No review ran: the project turns the review off.
{{- else if .ReviewFailed}}
- The review gave no verdict: {{.ReviewFailed}}
{{- end}}
{{- with .WhereToLook}}

Where to look:
{{range .}}
- {{.}}
{{- end}}
{{- end}}
{{- with .Assumptions}}

The agent made these choices without asking:
{{range .}}
- {{.}}
{{- end}}
{{- end}}
{{- if or .Open .Minor}}

The review found these, and they are still open:
{{range .Open}}
{{template "pull_request_finding" .}}
{{- end}}
{{- range .Minor}}
{{template "pull_request_finding" .}}
{{- end}}
{{- end}}
