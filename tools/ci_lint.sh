#!/bin/bash
set -u
root=$(git rev-parse --show-toplevel)
cd "$root" || exit 1
PY=${PY:-$(command -v python3.12 || command -v python3)}
failed=()
step() {
  local name=$1; shift
  echo "== $name"
  "$@" || failed+=("$name")
}

step "gofmt" bash -c 'for mod in server clients/go; do [ -f "$mod/go.mod" ] || continue; bad=$(cd "$mod" && gofmt -l .); [ -z "$bad" ] || { echo "$bad"; exit 1; }; done'
step "go build" bash -c 'for mod in server clients/go; do [ -f "$mod/go.mod" ] || continue; (cd "$mod" && go build ./...) || exit 1; done'
step "go vet" bash -c 'for mod in server clients/go; do [ -f "$mod/go.mod" ] || continue; (cd "$mod" && go vet ./...) || exit 1; done'
step "golangci-lint ratchet" "$PY" tools/golint.py ${CI:+--require}
step "python lint ratchet (ruff ALL + mypy strict)" "$PY" tools/py_lint.py
step "no new comments" "$PY" tools/comment_lint.py
step "names say what they hold, output is English" "$PY" tools/naming_lint.py --all
step "no silent skips" "$PY" tools/silent_skip_lint.py
step "no unit tests" bash -c 'bad=$(git ls-files "*_test.go" "test_*.py" "*_test.py"); [ -z "$bad" ] || { echo "$bad"; exit 1; }'

if [ ${#failed[@]} -gt 0 ]; then
  echo "CI LINT RED: ${failed[*]}"
  exit 1
fi
echo "CI LINT GREEN"
