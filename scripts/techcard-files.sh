#!/usr/bin/env bash
# techcard-files.sh — file every tech card's media and files into the library tree
# (collection / item / {dxf, moodboard, prototyping, fittings / <date>, other}) through the admin
# REST gateway: POST /api/admin/library/tech-cards/file (Admin.FileTechCardsIntoLibrary, 0492).
#
#   ADMIN_TOKEN=<jwt> scripts/techcard-files.sh [--env grbpwr-beta|lekalo-beta|lekalo-prod] [--apply]
#
# Default: --env grbpwr-beta, DRY RUN (counts only, writes nothing). --apply files for real.
# The call runs in the token's team. Apply on lekalo-prod also needs CONFIRM_PROD=yes.
# TECHCARD_FILES_BASE_URL overrides the backend origin (e.g. http://localhost:8081).
set -euo pipefail

env_name="grbpwr-beta"
apply=false
while [[ $# -gt 0 ]]; do
  case "$1" in
    --env) env_name="${2:-}"; shift 2 ;;
    --env=*) env_name="${1#--env=}"; shift ;;
    --apply) apply=true; shift ;;
    -h|--help) sed -n '2,10p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done

case "$env_name" in
  grbpwr-beta) base="https://backend-beta.grbpwr.com" ;;
  lekalo-beta) base="https://api.beta.lekalo.studio" ;;
  lekalo-prod) base="https://api.lekalo.studio" ;;
  *) echo "unknown --env: $env_name (grbpwr-beta | lekalo-beta | lekalo-prod)" >&2; exit 2 ;;
esac
base="${TECHCARD_FILES_BASE_URL:-$base}"
base="${base%/}"

if [[ -z "${ADMIN_TOKEN:-}" ]]; then
  echo "ADMIN_TOKEN is not set (an admin JWT of the team to file)" >&2
  exit 2
fi
if $apply && [[ "$env_name" == "lekalo-prod" && "${CONFIRM_PROD:-}" != "yes" ]]; then
  echo "refusing --apply on lekalo-prod without CONFIRM_PROD=yes" >&2
  exit 2
fi
command -v jq >/dev/null || { echo "jq is required" >&2; exit 2; }

dry_run=true
$apply && dry_run=false
echo "env: $env_name ($base) · $($apply && echo apply || echo 'dry run')" >&2

body_file="$(mktemp)"
trap 'rm -f "$body_file"' EXIT
code="$(curl -sS -o "$body_file" -w '%{http_code}' -X POST "$base/api/admin/library/tech-cards/file" \
  -H "Grpc-Metadata-Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  --data "{\"dryRun\": $dry_run}")"
if [[ "$code" != "200" ]]; then
  echo "HTTP $code" >&2
  cat "$body_file" >&2
  echo >&2
  exit 1
fi

# protojson omits zero values: default every number to 0.
jq -r '
  def n(f): (f // 0 | tostring);
  "cards \(n(.cards)) · folders created \(n(.foldersCreated)) · media filed \(n(.mediaFiled)) · files filed \(n(.filesFiled)) · patterns mirrored \(n(.patternsMirrored))",
  ((.collections // [])[] |
    "  \(.collection // "")\t cards \(n(.cards)) · folders \(n(.foldersCreated)) · media \(n(.mediaFiled)) · files \(n(.filesFiled)) · patterns \(n(.patternsMirrored))")
' "$body_file"
