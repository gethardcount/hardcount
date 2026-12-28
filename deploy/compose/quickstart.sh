#!/usr/bin/env bash
#
# quickstart.sh — start Hardcount on this machine with only Docker installed.
#
#   ./quickstart.sh                start Hardcount and create the first login
#   ./quickstart.sh demo           run the demo: prepaid credit, token usage, and an invoice paid from the credit
#   ./quickstart.sh stop           stop Hardcount, keeping its data
#   ./quickstart.sh destroy        stop Hardcount and DELETE its data (asks first)
#   ./quickstart.sh destroy --yes  the same, without asking
#
# The dashboard is served on port 8080 of this machine only (127.0.0.1).
# To use another port:
#   HARDCOUNT_PORT=9000 ./quickstart.sh
#
# It pulls the published release images, so nothing is built from source and
# Go, Node and jq are not needed. To build from this checkout instead, run
# `./quickstart.sh --build`.
#
# It acts only on the .env it writes in this folder, and only on the Docker
# Compose project that .env names (hardcount-quickstart). It refuses an .env
# made by hand, such as one for a server install. Every quick start uses that
# project, so it also refuses while a quick start in another folder has it.
# It takes its settings from the .env only, never from your shell.
#
# This is for trying Hardcount on your own machine. It runs with APP_ENV=local, so
# the dashboard works over plain HTTP at http://localhost in every browser.
# For a server, follow README.md in this directory: it explains each setting
# this script fills in for you, and runs in production mode.

set -euo pipefail
cd "$(dirname "$0")"

# The release this script starts. Bumped with each release.
HARDCOUNT_VERSION="v0.16.1"
# The dashboard and API are served on this port. Override: HARDCOUNT_PORT=9000 ./quickstart.sh
PORT_DEFAULT="${HARDCOUNT_PORT:-8080}"
CREDS=quickstart-credentials.json
# The Docker Compose project every new .env names, in every folder.
NEW_PROJECT=hardcount-quickstart
# The start of the first line of every .env this script writes, in this
# release and every earlier one. An .env without it was made by hand.
MARKER="# Written by quickstart.sh"

say()  { printf '%s\n' "$*"; }
fail() { printf 'quickstart: %s\n' "$*" >&2; exit 1; }

command -v docker >/dev/null 2>&1 || fail "Docker is not installed. Get it from https://docs.docker.com/get-docker/"
docker compose version >/dev/null 2>&1 || fail "the Docker Compose plugin is missing (need 'docker compose', Docker 24 or newer)."
docker info >/dev/null 2>&1 || fail "Docker is not running, or this user cannot use it. Start Docker and run this again. On Linux, add yourself to the docker group (then log out and back in), or run this with sudo."

# 32 random bytes as 64 hex characters, without needing openssl.
rand_hex() { head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; }

# use_own_env returns 1 when this folder has no .env. It stops the script
# when the .env was not written by quickstart.sh: that .env belongs to another
# install, such as one made by hand from README.md, and destroy would delete
# its database and its encryption key. Otherwise it sets PROJECT to the
# Compose project the .env names.
use_own_env() {
  [ -f .env ] || return 1
  case "$(head -n 1 .env)" in
    "$MARKER"*) ;;
    *)
      printf '%s\n' \
        "quickstart: deploy/compose/.env was not written by quickstart.sh, so it belongs to" \
        "another Hardcount install, such as one set up for a server. quickstart.sh does" \
        "not touch that install. To try Hardcount on this machine as well, clone it into" \
        "another folder and run ./quickstart.sh there." >&2
      exit 1 ;;
  esac
  PROJECT=$(sed -n 's/^COMPOSE_PROJECT_NAME=//p' .env | tail -1)
  PROJECT=${PROJECT:-$NEW_PROJECT}
}

# only_this_folder stops the script when a quick start in another folder has
# PROJECT. Every quick start names the same project, so the two would share
# one database: a start here would run it with this folder's secrets, which
# cannot open it, and destroy here would delete it. Compose labels each
# container with the folder it was started from.
only_this_folder() {
  local here dirs dir
  here=$(pwd -P)
  dirs=$(docker ps -a --filter "label=com.docker.compose.project=$PROJECT" \
    --format '{{.Label "com.docker.compose.project.working_dir"}}' | sort -u) ||
    fail "could not list the Docker containers."
  while IFS= read -r dir; do
    # The label keeps the path as Compose saw it, which can go through a
    # symlink, so compare the folders it names.
    if [ -z "$dir" ] || [ "$(cd "$dir" 2>/dev/null && pwd -P)" = "$here" ]; then continue; fi
    printf '%s\n' \
      "quickstart: the quick start in $dir already uses" \
      "Docker Compose project $PROJECT. Every quick start uses that project, so two" \
      "folders would share one database." >&2
    if [ -d "$dir" ]; then
      say "Use Hardcount from that folder, or run './quickstart.sh destroy' there first." >&2
    else
      printf '%s\n' \
        "That folder no longer exists. If you do not need its data, delete it with:" \
        "  cd / && docker compose -p $PROJECT down -v" >&2
    fi
    exit 1
  done <<EOF
$dirs
EOF
}

# no_old_data stops a start that would write a new .env while Docker still
# holds data in PROJECT. A quick start whose .env was deleted, or whose
# containers were removed, leaves it. New secrets cannot open that data, and
# destroy here would then delete it.
no_old_data() {
  local vols
  vols=$(docker volume ls -q --filter "label=com.docker.compose.project=$PROJECT") ||
    fail "could not list the Docker volumes."
  [ -n "$vols" ] || return 0
  printf '%s\n' \
    "quickstart: Docker still holds the data of a quick start in project $PROJECT" \
    "(volume $(printf '%s' "$vols" | tr '\n' ' ')), and this folder has no .env for it." \
    "A new .env cannot open that data. If another folder holds its .env, run" \
    "./quickstart.sh there. If you do not need that data, delete it with:" \
    "  cd / && docker compose -p $PROJECT down -v" >&2
  exit 1
}

# shell_settings prints the names Compose would take from the shell before
# the .env: every name docker-compose.yml reads, every name the .env sets, and
# the COMPOSE_ settings, which can point Compose at other files. After
# `set -a; . ./.env` for a server install, the shell holds that server's port,
# mode and secrets.
shell_settings() {
  {
    grep -o '[$]{[A-Za-z_][A-Za-z0-9_]*' docker-compose.yml | cut -c3-
    sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' .env
    compgen -e | grep '^COMPOSE_' || true
  } | sort -u
}

# Every Compose call names the project, so Compose never falls back to this
# folder's name ("compose"), which an install made by hand here uses. It runs
# without the shell's settings, so Compose takes them from the .env only.
dc() {
  # shellcheck disable=SC2046 # one variable name per word
  (unset -v $(shell_settings); docker compose -p "$PROJECT" "$@")
}

# Run a request from inside the stack, so the host needs no curl.
in_stack() { dc exec -T nginx "$@"; }

# The host port. NGINX_HTTP_PORT is 127.0.0.1:8080, or 8080 in an .env that
# an earlier quickstart.sh wrote.
port() { sed -n 's/^NGINX_HTTP_PORT=//p' .env 2>/dev/null | tail -1 | sed 's/.*://'; }

write_env() {
  local build="$1"
  umask 077
  {
    echo "${MARKER} on $(date -u +%Y-%m-%dT%H:%M:%SZ). Keep this file private."
    echo "POSTGRES_PASSWORD=$(rand_hex 24)"
    echo "HARDCOUNT_APP_DB_PASSWORD=$(rand_hex 24)"
    echo "HARDCOUNT_ENCRYPTION_KEY=$(rand_hex 32)"
    echo "HARDCOUNT_BOOTSTRAP_TOKEN=$(rand_hex 32)"
    # Its own project name, so it shares no containers or data volume with a
    # development checkout or an install made by hand from this directory.
    # Every quick start writes this name, and only_this_folder keeps a second
    # folder off it.
    echo "COMPOSE_PROJECT_NAME=${NEW_PROJECT}"
    # Local mode, because this install is served over plain HTTP. Production
    # mode always marks the sign-in cookie Secure, and Safari does not keep a
    # Secure cookie at http://localhost, so sign-in would fail there.
    echo "APP_ENV=local"
    # This machine only: local mode serves the dashboard, and a live key, over
    # plain HTTP. From another machine, use an SSH tunnel (docs/quick-start.md).
    echo "NGINX_HTTP_PORT=127.0.0.1:${PORT_DEFAULT}"
    # Where Stripe returns a customer: after they save a card from a setup
    # link, and after they pay on the hosted invoice page. It has no
    # default, so without it those pages refuse.
    echo "HOSTED_INVOICE_BASE_URL=http://localhost:${PORT_DEFAULT}"
    # Where a password link points. Without it, password-link makes no link,
    # so nobody can be added to the team.
    echo "DASHBOARD_BASE_URL=http://localhost:${PORT_DEFAULT}"
    if [ "$build" = no ]; then
      echo "HARDCOUNT_IMAGE=ghcr.io/gethardcount/hardcount:${HARDCOUNT_VERSION}"
      echo "HARDCOUNT_DASHBOARD_IMAGE=ghcr.io/gethardcount/hardcount-dashboard:${HARDCOUNT_VERSION}"
    fi
  } > .env
  say "Wrote .env with four new secrets."
}

wait_healthy() {
  for _ in $(seq 1 90); do
    if in_stack wget -qO- http://hardcount-api:8080/health >/dev/null 2>&1; then return 0; fi
    sleep 2
  done
  dc logs --tail 30 hardcount-api >&2 || true
  fail "Hardcount did not become healthy in three minutes. The last log lines are above."
}

json_field() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" "$CREDS" | head -1; }

bootstrap() {
  if [ -s "$CREDS" ]; then return 0; fi
  local token reply err status errf
  token=$(sed -n 's/^HARDCOUNT_BOOTSTRAP_TOKEN=//p' .env | tail -1)
  errf=$(mktemp)
  # busybox wget prints the body of a 2xx only. On any other status it
  # prints "server returned error: HTTP/1.1 <code> <reason>" to stderr.
  if reply=$(in_stack wget -qO- \
      --header "Authorization: Bearer ${token}" \
      --header "Content-Type: application/json" \
      --post-data '{"tenant_name":"My company"}' \
      http://hardcount-api:8080/v1/bootstrap 2>"$errf"); then
    rm -f "$errf"
    umask 077
    printf '%s\n' "$reply" > "$CREDS"
    return 0
  fi
  err=$(tr -d '\r' < "$errf" | head -3); rm -f "$errf"
  status=$(printf '%s\n' "$err" | sed -n 's/.*server returned error: HTTP\/[0-9.]* \([0-9][0-9][0-9]\).*/\1/p' | head -1)
  say ""
  if [ "$status" = 409 ]; then
    # 409 is the only answer that means a first login already exists.
    say "The first login was created earlier, and its password is shown only once."
    say "If you have lost it, run './quickstart.sh destroy' and start again."
    return 1
  fi
  # Anything else (a rate limit, a server error, no answer) created nothing:
  # the first login is made in one transaction, so trying again is safe.
  say "Hardcount could not create the first login: ${err:-no reply from Hardcount}"
  if [ "$status" = 429 ]; then
    say "Hardcount is limiting requests. Wait a minute, then run ./quickstart.sh again."
  else
    say "See 'docker compose logs hardcount-api' for the cause, then run ./quickstart.sh again."
  fi
  say "Your data is kept. Do not run destroy for this."
  exit 1
}

show_login() {
  local p; p=$(port); p=${p:-$PORT_DEFAULT}
  say ""
  say "Hardcount is running."
  say ""
  say "  Dashboard   http://localhost:${p}"
  say "  Email       $(json_field owner_email)"
  say "  Password    $(json_field owner_password)"
  say "  Test key    $(json_field secret_key_test)"
  say ""
  say "Open the dashboard address in your browser and sign in with this email and"
  say "password. The password is shown only once. The dashboard opens in test mode,"
  say "where no real money moves."
  say ""
  say "These are also saved in deploy/compose/${CREDS}. Keep that file private:"
  say "it also holds a live key, which can charge real cards once Stripe is connected."
  say ""
  say "Next: ./quickstart.sh demo"
  say "  It sells a demo customer prepaid credit, bills a month of AI token usage"
  say "  and pays the invoice from the credit, then prints links to the invoice and"
  say "  the customer."
  say "  What each demo step does: docs/quick-start.md"
}

# say_version names the version this start runs: the one in the .env, not this
# script's own. A newer script never changes the .env, because an upgrade
# changes the database and cannot be undone.
say_version() {
  local image version
  image=$(sed -n 's/^HARDCOUNT_IMAGE=//p' .env | tail -1)
  case "$image" in
    "") say "Starting the Hardcount you built from this checkout."; return ;;
    *@*) say "Starting the image your .env names: $image"; return ;;
    ghcr.io/gethardcount/hardcount:*) version=${image##*:} ;;
    *) say "Starting the image your .env names: $image"; return ;;
  esac
  say "Starting Hardcount ${version} from the published images."
  say "The first start downloads them, which can take a few minutes."
  if [ "$version" != "$HARDCOUNT_VERSION" ]; then
    say "This script is from ${HARDCOUNT_VERSION}, but this install stays on ${version}, the version"
    say "its .env names. To change it, follow \"Upgrade a quick start\" in docs/upgrades.md."
  fi
}

cmd_up() {
  local build="$1"
  use_own_env || PROJECT=$NEW_PROJECT
  only_this_folder
  if [ ! -f .env ]; then
    no_old_data
    write_env "$build"
    use_own_env
  fi
  if [ "$build" = yes ]; then
    say "Building Hardcount from this checkout. This takes a few minutes the first time."
    dc up -d --build --remove-orphans
  else
    say_version
    dc up -d --no-build --remove-orphans
  fi || fail "Docker could not start the stack. If the message above says a port is already in use, run './quickstart.sh destroy', then 'HARDCOUNT_PORT=9000 ./quickstart.sh'."
  say "Waiting for Hardcount to be ready..."
  wait_healthy
  if bootstrap; then show_login; fi
}

cmd_demo() {
  use_own_env || fail "run ./quickstart.sh first."
  only_this_folder
  [ -s "$CREDS" ] || fail "run ./quickstart.sh first."
  dc ps --status running --quiet nginx | grep -q . || fail "Hardcount is not running. Run ./quickstart.sh first."
  local key net p
  key=$(json_field secret_key_test)
  net=$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}}{{end}}' "$(dc ps -q nginx)")
  p=$(port); p=${p:-$PORT_DEFAULT}
  # The demo script needs bash, curl and jq. Run it in a small container on
  # the stack's network so the host needs none of them.
  docker run --rm --network "$net" \
    -v "$(cd ../.. && pwd)/scripts:/scripts:ro" \
    -e HARDCOUNT_BASE=http://nginx \
    -e HARDCOUNT_DASHBOARD_URL="http://localhost:${p}" \
    -e HARDCOUNT_PUBLIC_URL="http://localhost:${p}" \
    alpine:3.22 sh -c 'apk add --no-cache -q bash curl jq coreutils >/dev/null && bash /scripts/demo.sh "$0"' "$key"
}

cmd_stop() {
  if ! use_own_env; then
    say "This folder has no quickstart install (no .env), so nothing was stopped."
    return 0
  fi
  only_this_folder
  dc stop
  say "Stopped. Your data is kept. Run ./quickstart.sh to start again."
}

cmd_destroy() {
  local answer=""
  case "${1:-}" in
    "" | --yes) ;;
    *) fail "unknown option '$1'. Try: ./quickstart.sh destroy --yes" ;;
  esac
  if ! use_own_env; then
    say "This folder has no quickstart install (no .env), so nothing was deleted."
    return 0
  fi
  only_this_folder
  if [ "${1:-}" != --yes ]; then
    say "This deletes the quickstart install in Docker Compose project ${PROJECT}:"
    say "its database, .env and ${CREDS}. It cannot be undone."
    printf 'Type %s to delete it: ' "$PROJECT"
    # A typed answer ends the prompt line itself; piped input does not.
    if ! read -r answer || [ ! -t 0 ]; then say ""; fi
    [ "$answer" = "$PROJECT" ] || fail "nothing was deleted. To delete it, type ${PROJECT}, or run './quickstart.sh destroy --yes'."
  fi
  dc down -v --remove-orphans
  rm -f "$CREDS" .env
  say "Stopped, and the data of this quickstart install is deleted."
}

case "${1:-up}" in
  up)        cmd_up no ;;
  --build)   cmd_up yes ;;
  demo)      cmd_demo ;;
  stop)      cmd_stop ;;
  destroy)   cmd_destroy "${2:-}" ;;
  -h|--help|help) sed -n '3,23p' "$0" | sed 's/^# \{0,1\}//' ;;
  *) fail "unknown command '$1'. Try: ./quickstart.sh --help" ;;
esac
