#!/usr/bin/env bash
# Print the directory of every Go module in the repository, one per line, sorted.
# Works for go.work workspaces, a single root module, and nested modules alike.
set -euo pipefail
find . -name go.mod -not -path '*/node_modules/*' -not -path '*/vendor/*' -not -path './.git/*' -print0 \
  | xargs -0 -n1 dirname | sort
