#!/usr/bin/env bash
set -u

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
action="${1:-}"
if [ -z "$action" ]; then
  echo "usage: $0 <vet|lint|test|build|security>" >&2
  exit 2
fi
shift || true

status=0
for modfile in $(find "$root" -name go.mod -not -path '*/.git/*' -not -path '*/.venv/*' -not -path '*/node_modules/*' | sort); do
  dir="$(dirname "$modfile")"
  module="${dir#"$root"}"
  if [ -z "$module" ]; then
    module="."
  else
    module="${module#/}"
  fi
  echo "==> ${module}: ${action}"
  case "$action" in
    vet)
      (cd "$dir" && go vet ./...)
      ;;
    lint)
      (cd "$dir" && test -z "$(gofmt -l .)" && golangci-lint run ./...)
      ;;
    test)
      (cd "$dir" && go test ./...)
      ;;
    build)
      (cd "$dir" && go build ./...)
      ;;
    security)
      (cd "$dir" && govulncheck ./... && gosec -severity high -confidence medium ./...)
      ;;
    *)
      echo "unknown action: ${action}" >&2
      exit 2
      ;;
  esac
  result=$?
  if [ "$result" -ne 0 ]; then
    echo "==> ${module}: ${action} failed (exit ${result})" >&2
    status=1
  fi
done

exit "$status"
