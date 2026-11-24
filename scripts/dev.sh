#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

if [[ "${DAILY_AUTH_MODE:-development}" != development || -n "${DAILY_OIDC_ISSUER:-}" || -n "${DAILY_OIDC_CLIENT_ID:-}" ]]; then
    printf 'Use the development authentication settings with scripts/dev.sh.\n' >&2
    exit 1
fi
export DAILY_AUTH_MODE=development

if ! command -v go >/dev/null 2>&1; then
    printf 'Install the Go version from go.mod to start the development server.\n' >&2
    exit 1
fi

if [[ -z "${DAILY_DATABASE_URL:-}" ]]; then
    if ! docker compose version >/dev/null 2>&1; then
        printf 'Install Docker Compose or set DAILY_DATABASE_URL to a separate development database.\n' >&2
        exit 1
    fi
    export DAILY_DEV_DB_PORT="${DAILY_DEV_DB_PORT:-55438}"
    if [[ ! "$DAILY_DEV_DB_PORT" =~ ^[1-9][0-9]{0,4}$ ]] || (( DAILY_DEV_DB_PORT > 65535 )); then
        printf 'DAILY_DEV_DB_PORT must be a port from 1 to 65535.\n' >&2
        exit 1
    fi
    docker compose -f compose.yaml up --detach --wait --wait-timeout 60 postgres
    export DAILY_DATABASE_URL="postgresql://development:development@127.0.0.1:${DAILY_DEV_DB_PORT}/lately_dev?sslmode=disable"
fi

create_token() (
    umask 077
    temporary_token=$(mktemp "${1}.XXXXXXXX")
    trap 'rm -f -- "$temporary_token"' EXIT
    openssl rand -hex 24 > "$temporary_token"
    # Publish the completed file and keep the first token if another launch wins.
    if ! ln -- "$temporary_token" "$1" 2>/dev/null && [[ ! -f "$1" ]]; then
        printf 'Could not save the development token to %s.\n' "$1" >&2
        exit 1
    fi
)

build_dir="$PWD/.build/dev"
mkdir -p -- "$build_dir"
if [[ -z "${DAILY_DEV_TOKEN:-}" ]]; then
    token_file="$build_dir/token"
    if [[ ! -e "$token_file" && ! -L "$token_file" ]]; then
        create_token "$token_file"
    fi
    if [[ ! -f "$token_file" || -L "$token_file" ]]; then
        printf 'Expected a regular development token file at %s.\n' "$token_file" >&2
        exit 1
    fi
    chmod 600 "$token_file"
    export DAILY_DEV_TOKEN
    DAILY_DEV_TOKEN=$(<"$token_file")
    printf 'Development token file: %s\n' "$token_file"
fi

go build -o "$build_dir/server" ./cmd/server
exec "$build_dir/server"
