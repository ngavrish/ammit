#!/bin/sh
set -e
root=$(git rev-parse --show-toplevel)
cd "$root"
chmod +x .githooks/*
git config core.hooksPath .githooks
echo "hooks: core.hooksPath -> .githooks"
command -v ruff >/dev/null 2>&1 || echo "note: pip install ruff==0.16.6 mypy"
