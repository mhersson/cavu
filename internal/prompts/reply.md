CAVU wrote this comment {{if .Batch}}for the batch **{{.Batch}}**, after an agent worked unattended in the session of its task {{.TaskID}}{{else}}for task {{.TaskID}}, after an agent worked unattended{{end}} on the reviewers' requests on this pull request.

{{with .Summary}}{{.}}{{else}}The agent gave no summary of its work.{{end}}

{{if .Changed}}The agent changed the code: its new commits are on this pull request.{{else}}The agent left the code as it is: it added no commit to this pull request.{{end}}
