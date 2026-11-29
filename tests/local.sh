#!/bin/sh
set -eu
project="worktrail-check-$$"
compose() {
    docker compose --project-name "$project" -f tests/compose.yml "$@"
}
trap 'compose down --remove-orphans' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
compose up --build --abort-on-container-exit --exit-code-from check
