package analyze

import (
	"bytes"
	"fmt"
	"html/template"
)

var page = template.Must(template.New("r").Funcs(template.FuncMap{
	"pct":  func(x float64) string { return fmt.Sprintf("%.0f%%", 100*x) },
	"pct1": func(x float64) string { return fmt.Sprintf("%.1f%%", 100*x) },
	"secs": secs,
	"secsOr": func(x float64) string {
		return secsOr(x)
	},
	"bar": func(x, max float64) string {
		if max <= 0 {
			return "0"
		}
		return fmt.Sprintf("%.1f", 100*x/max)
	},
}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Fetchahead report</title>
<style>
:root{--bg:#fff;--fg:#14171f;--muted:#5b6170;--line:#e3e5ea;--accent:#2563eb;--tint:#eef3ff}
@media (prefers-color-scheme:dark){:root{--bg:#0f1115;--fg:#e8eaf0;--muted:#9aa0ad;--line:#262a33;--accent:#6ea0ff;--tint:#18213a}}
body{margin:0;background:var(--bg);color:var(--fg);font:15px/1.5 system-ui,-apple-system,Segoe UI,sans-serif}
main{max-width:880px;margin:0 auto;padding:32px 16px 64px}
h1{font-size:22px;margin:0 0 4px}h2{font-size:16px;margin:32px 0 8px}
.muted{color:var(--muted)}.verdict{background:var(--tint);border-left:3px solid var(--accent);padding:12px 16px;border-radius:6px;margin:20px 0}
.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(160px,1fr));gap:12px}
.card{border:1px solid var(--line);border-radius:8px;padding:12px}.card b{display:block;font-size:22px}
table{width:100%;border-collapse:collapse;font-variant-numeric:tabular-nums}th,td{text-align:left;padding:6px 8px;border-bottom:1px solid var(--line)}
th{font-weight:600;color:var(--muted);font-size:13px}td.n{text-align:right}
.bar{height:8px;background:var(--accent);border-radius:4px;min-width:1px}
</style></head><body><main>
<h1>Fetchahead report</h1>
<div class="muted">{{.Conversations}} conversations · {{.Calls}} tool calls · formats: {{range $i,$f := .Formats}}{{if $i}}, {{end}}{{$f}}{{end}}</div>
<div class="verdict">{{.Verdict}}</div>
{{if .Timed}}<h2>Where the time goes</h2><div class="grid">
<div class="card"><span class="muted">Agent time</span><b>{{secs .TotalSec}}</b></div>
<div class="card"><span class="muted">Waiting for tools</span><b>{{pct .ToolShare}}</b>{{secs .ToolSec}}</div>
<div class="card"><span class="muted">Projected saving</span><b>{{pct1 .ProjectedPct}}</b>{{secs .ProjectedSec}}</div>
<div class="card"><span class="muted">Median model gap</span><b>{{secs .MedianGapSec}}</b>before a call</div>
</div>{{end}}
<h2>How predictable the next call is</h2><div class="grid">
<div class="card"><span class="muted">Exact in 1 guess</span><b>{{pct .Hit1}}</b></div>
<div class="card"><span class="muted">Exact in 3 guesses</span><b>{{pct .Hit3}}</b></div>
<div class="card"><span class="muted">Ready early</span><b>{{pct .Coverage}}</b>precision {{pct .Precision}}</div>
<div class="card"><span class="muted">Extra calls</span><b>{{printf "%.2f" .ExtraCalls}}</b>per real call</div>
</div>
<p class="muted">Each call is predicted by a model that has seen only earlier calls, as the proxy learns in production. Threshold {{.Threshold}}. Back-to-back calls only. First half {{pct1 .FirstHalf}}, second half {{pct1 .SecondHalf}}.</p>
<h2>Tools</h2>
<table><tr><th>Tool</th><th class="n">Calls</th><th class="n">Total</th><th class="n">Median</th><th class="n">p95</th><th class="n">Ready early</th><th style="width:22%"></th></tr>
{{$max := 0.0}}{{range .Tools}}{{if gt .TotalSec $max}}{{$max = .TotalSec}}{{end}}{{end}}
{{range .Tools}}<tr><td>{{.Tool}}{{if .ReadOnly}} <span class="muted">read-only</span>{{end}}</td><td class="n">{{.Calls}}</td><td class="n">{{secsOr .TotalSec}}</td><td class="n">{{secsOr .MedianSec}}</td><td class="n">{{secsOr .P95Sec}}</td><td class="n">{{pct .HitRate}}</td><td><div class="bar" style="width:{{bar .TotalSec $max}}%"></div></td></tr>
{{end}}</table>
{{range .Notes}}<p class="muted">Note: {{.}}</p>{{end}}
<p class="muted">Generated {{.Generated.Format "2006-01-02 15:04 MST"}} by Fetchahead. The report holds tool names and timings only, never arguments or results.</p>
</main></body></html>
`))

// HTML renders the report as a single offline page.
func (r *Report) HTML() []byte {
	var b bytes.Buffer
	if err := page.Execute(&b, r); err != nil {
		return []byte("report error: " + template.HTMLEscapeString(err.Error()))
	}
	return b.Bytes()
}
