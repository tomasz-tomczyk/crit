{{if gt .unresolved_count 0}}Story-mode review approved with comments: make these last changes against the actual source files, then you're done. Don't start another review round.

{{.comments_unresolved_json}}{{else}}Story-mode review approved. All comments are resolved.{{end}}{{if .responder}}

{{.responder}} responded on crit-web ({{.state}}).{{end}}{{if .summary}}

Reviewer summary: {{.summary}}{{end}}

Story mode is an editorial view over the underlying diff. Do not edit, regenerate, or patch the saved story JSON unless the user explicitly asks for that.
