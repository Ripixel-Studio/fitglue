# fitglue.tech (Firebase Hosting)

The default Hosting site of `fitglue-server-prod` serves `fitglue.tech`. Since
F4.3 (2026-12-12) it is a static site with three jobs:

1. **Showcase redirects** (S4.1). These were in `fitglue-web/firebase.json` and
   are copied here unchanged:
   - `/@james/<week-NN-YYYY|month-NN-YYYY|year-YYYY>` → 301 `https://james.ripixel.co.uk/life/roundup/<key>`
   - `/@james/<slug>` → 301 `https://james.ripixel.co.uk/life/activity/<slug>/`
   - `/@james`, `/@james/…/…`, `/showcase`, `/showcase/<x>` → 301 `https://james.ripixel.co.uk/life`
   - any other `/@<name>` → 302 `/`
2. **`/` answers 200** with a short page. Google's OAuth consent screen for the
   `googlehealth` client (External, In production) names fitglue.tech, so the
   home page and `/privacy` must keep resolving.
3. **Legal pages**: `/privacy`, `/terms` and `/security`. The text is copied
   word for word from the old marketing site (last updated February 2026); only
   the page chrome changed.

The old marketing pages (`/how-it-works`, `/features`, `/about`, `/help/*`,
`/guides/*`, `/auth/*`, `/app/*`, …) 301 to `/`. The Cloud Run rewrites
(`/api/*`, `/hooks/*`) are gone, along with the services they pointed at.

`assets.fitglue.tech` is a separate Hosting site. Terraform owns it
(`terraform/firebase.tf`) and it does not use this directory.

## Deploy

From the box:

```bash
make deploy-hosting                  # live
make deploy-hosting CHANNEL=check    # preview channel, expires after 1 day; prints its URL
```

`deploy.sh` puts `~/.npm-global/bin` on PATH for the firebase CLI and unsets
`GOOGLE_APPLICATION_CREDENTIALS`. The CLI then falls back to Application
Default Credentials, which on the box is James's user credential (`gcloud auth
application-default login` as him). The `fitglue-box` service account cannot
deploy Hosting. No CI deploys this site.

Roll back with `firebase hosting:rollback --project fitglue-server-prod`, or by
redeploying an earlier commit.

## Check

```bash
for p in / /@james /@james/<slug> /@james/week-49-2026 /showcase/x /privacy; do
  curl -s -o /dev/null -w "%{http_code} %{redirect_url}  $p\n" "https://fitglue.tech$p"
done
```
