{{if gt .unresolved_count 0}}Approved with comments: make these last changes, then you're done. Don't start another review round.

{{.comments_unresolved_json}}{{else if eq .total_count 0}}Review approved with no comments — no changes requested.{{else}}Review approved. All comments are resolved — proceed with implementation.{{end}}{{if .summary}}

Reviewer summary: {{.summary}}{{end}}
