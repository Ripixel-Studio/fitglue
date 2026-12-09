package server

import (
	"html/template"
	"net/http"
	"strings"
)

// The OAuth callback ends in the browser that approved the connection. There
// is no web app any more (fitglue.tech/app was retired with the cloud), so the
// callback answers with this page itself instead of redirecting somewhere.

var connectResultPage = template.Must(template.New("connect").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} · FitGlue</title>
<style>
body{font-family:system-ui,sans-serif;background:#0f1115;color:#e8e8e8;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0}
.c{max-width:340px;margin:16px;padding:28px;border-radius:14px;background:#181b22;text-align:center}
.i{font-size:44px}.ok{color:#4ade80}.bad{color:#f87171}
h1{font-size:22px;font-weight:600;margin:8px 0}
p{color:#9aa3b2;font-size:15px;line-height:1.4}
code{background:#232733;padding:2px 6px;border-radius:5px}
</style></head><body><div class="c">
{{if .OK}}<div class="i ok">&#10003;</div>{{else}}<div class="i bad">&#10007;</div>{{end}}
<h1>{{.Title}}</h1>
{{if .OK}}<p>FitGlue has the token. You can close this tab.</p>
{{else}}<p>Reason: <code>{{.Reason}}</code></p><p>Run <code>fitgluectl connect {{.Provider}}</code> again to retry.</p>{{end}}
<p>Check with <code>fitgluectl connections</code>.</p>
</div></body></html>
`))

type connectResult struct {
	OK       bool
	Title    string
	Provider string
	Reason   string
}

// providerLabel is the provider's display name for the result page.
func providerLabel(provider string) string {
	switch provider {
	case "googlehealth":
		return "Google Health"
	case "trainingpeaks":
		return "TrainingPeaks"
	case "github":
		return "GitHub"
	case "":
		return "Provider"
	}
	return strings.ToUpper(provider[:1]) + provider[1:]
}

// writeConnectResult renders the end of a connect. errCode "" is success (200);
// anything else is the failure reason, shown on a 400 page. The reason is the
// same short code the old /app/connections?error= redirect carried.
func writeConnectResult(w http.ResponseWriter, provider, errCode string) {
	res := connectResult{OK: errCode == "", Provider: provider, Reason: errCode}
	status := http.StatusOK
	if res.OK {
		res.Title = providerLabel(provider) + " connected"
	} else {
		res.Title = "Couldn't connect " + providerLabel(provider)
		status = http.StatusBadRequest
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = connectResultPage.Execute(w, res)
}
