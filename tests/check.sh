#!/bin/sh
set -eu
files=$(gofmt -l cmd internal)
if [ -n "$files" ]; then
    printf 'Run gofmt on the following files\n%s\n' "$files" >&2
    exit 1
fi
go mod verify
go vet ./...
go test -race ./...
python tests/browser_flow.py
WORKTRAIL_POSTGRES_DSN="${TEST_POSTGRES_DSN:?expected an isolated test database}" python tests/browser_flow.py
