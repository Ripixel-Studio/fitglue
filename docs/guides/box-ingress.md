# Box ingress: Caddy + Tailscale Funnel

How FitGlue's webhooks and OAuth callbacks reach the box, where the services
run (rethink F3; the Cloud Run deployment is gone since F4). The authoritative
operational notes — routes table, install, Funnel on/off, security posture — are
in [`deploy/box/funnel.md`](../../deploy/box/funnel.md); this page is the
orientation.

## Shape

```
internet ──TLS──▶ Tailscale Funnel (jarvis.tail3065f7.ts.net:443)
                     └─http──▶ caddy 127.0.0.1:8100  (deploy/box/caddy/Caddyfile)
                                   ├─ /fg/webhook/*            → api-webhook 8101  /api/webhooks/*
                                   ├─ /fg/api/v2/oauth/*       → api-client  8102  /api/v2/oauth/*
                                   ├─ /fg/oauth/*              → api-client  8102  /api/v2/oauth/*  (alias)
                                   └─ *                        → 404, empty body
```

- Tailscale owns TLS (Let's Encrypt via the tailnet's HTTPS feature); Caddy
  never sees a certificate and runs with `auto_https off`.
- Caddy binds loopback only and is a systemd **user** unit,
  `fitglue-caddy.service` (`deploy/box/fitglue-caddy.service`), alongside the
  `fitglue-<svc>.service` units from F3.1. No sudo anywhere.
- Funnel is the only public door. The home screen (8790), dashboard (8787),
  voicebox (8788) and user (8103) stay tailnet-only; pipeline (8104), activity
  (8105) and destination (8106) are not routed at all — their messages come from
  the on-box SQLite queue in-process.

## Public URLs (registered with the providers)

| Input | URL |
|---|---|
| Strava webhook callback | `https://jarvis.tail3065f7.ts.net/fg/webhook/strava` |
| Fitbit subscriber endpoint | `https://jarvis.tail3065f7.ts.net/fg/webhook/fitbit` |
| Hevy webhook | `https://jarvis.tail3065f7.ts.net/fg/webhook/hevy` |
| OAuth callback (`fitgluectl connect`) | `https://jarvis.tail3065f7.ts.net/fg/api/v2/oauth/{provider}/callback` — what `oauthflow` builds from `FITGLUE_PUBLIC_BASE_URL=…/fg`; register this one. `/fg/oauth/{provider}/callback` is an alias (F3.5, `box-secrets.md`) |
| Liveness from outside | `https://jarvis.tail3065f7.ts.net/fg/webhook/health` |

## Day to day

```sh
systemctl --user status fitglue-caddy
caddy validate --config deploy/box/caddy/Caddyfile && systemctl --user reload fitglue-caddy
tail -f ~/.jarvis/logs/caddy-access.log | jq -c '{s:.status, m:.request.method, u:.request.uri, ip:.request.client_ip}'
tailscale funnel status
```

A 404 with an empty body from the public hostname means Caddy answered and the
path is not routed; a 502 means Caddy answered and the service behind that path
is down (`systemctl --user status 'fitglue-*'`); a TLS or connection error means
Funnel is off (`deploy/box/funnel.md` → Funnel).

## Changing routes

Edit `deploy/box/caddy/Caddyfile`, run `caddy validate`, open a PR. Keep the
rule: public paths live under `/fg/`, each maps to one loopback port, nothing
proxies a service wholesale (api-client's `/api/v2/*` beyond the OAuth
callback, user, pipeline, activity and destination are deliberately not
reachable). Adding a `tailscale serve` or `funnel` entry for any other port
makes it public — don't.
