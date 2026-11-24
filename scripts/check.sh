#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

if [[ -z "${DAILY_TEST_DATABASE_URL:-}" ]]; then
    if [[ "${CI:-}" == true ]]; then
        printf 'CI requires DAILY_TEST_DATABASE_URL for PostgreSQL integration tests.\n' >&2
        exit 1
    fi
    printf 'Set DAILY_TEST_DATABASE_URL to include PostgreSQL integration tests.\n' >&2
fi

unformatted=$(gofmt -l cmd internal)
if [[ -n "$unformatted" ]]; then
    printf 'Run gofmt on:\n%s\n' "$unformatted" >&2
    exit 1
fi

go vet ./...
go build ./...
go test -v -race -count=1 ./...
