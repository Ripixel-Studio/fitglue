#!/usr/bin/env bash
# Deploy the fitglue.tech site (Firebase Hosting, default site of
# fitglue-server-prod) from the box. See deploy/hosting/README.md.
#
#   deploy/hosting/deploy.sh              # live
#   deploy/hosting/deploy.sh <channel>    # preview channel, expires in 1 day
#
# Auth: the firebase CLI falls back to Application Default Credentials when it
# has no login of its own. On the box ADC is James's user credential
# (gcloud auth application-default login), so the service-account key the
# fitglue units use is deliberately unset here: fitglue-box cannot deploy
# Hosting.
set -euo pipefail
cd "$(dirname "$0")"
export PATH="$HOME/.npm-global/bin:$PATH"
unset GOOGLE_APPLICATION_CREDENTIALS
command -v firebase >/dev/null || { echo "firebase CLI not found (npm i -g firebase-tools)" >&2; exit 1; }

project=fitglue-server-prod
if [ $# -gt 0 ]; then
  firebase hosting:channel:deploy "$1" --expires 1d --project "$project" --non-interactive
else
  firebase deploy --only hosting --project "$project" --non-interactive \
    --message "fitglue $(git rev-parse --short HEAD 2>/dev/null || echo local)"
fi
