{{if .Complete -}}
CAVU wrote this pull request for the batch **{{.Name}}**, which is complete: it holds {{template "batch_tasks" .}}.
{{- else -}}
CAVU writes this pull request for the batch **{{.Name}}**, which is in progress: it holds {{template "batch_tasks" .}} so far, and CAVU adds each next task's change to it in turn.
{{- end}}

An agent made each task's change unattended, on top of the change of the task before it, and no person has read them yet.
{{- range .Sections}}

{{.}}
{{- end}}
{{- define "batch_tasks"}}{{if eq .Tasks 1}}task 1{{else}}tasks 1 to {{.Tasks}}{{end}} of {{.Size}}{{end}}
