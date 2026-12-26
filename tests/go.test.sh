#!/usr/bin/env bash
# Go unit tests, on the Go release that CI builds with (the `toolchain` line of go.mod, which
# actions/setup-go's `go-version-file: go.mod` also reads), not on whatever `go` is on the path.
# testdata/ (where parked spine tests live) is skipped by `go test ./...` by design.
set -euo pipefail
cd "$(dirname "$0")/.."

toolchain=$(sed -n 's/^toolchain[[:space:]]\{1,\}\([^[:space:]]\{1,\}\)$/\1/p' go.mod)
if [[ -z "$toolchain" ]]; then
  echo "go.test: go.mod has no toolchain line naming the Go release" >&2
  exit 1
fi

# The check runs with GOPROXY=off: a missing toolchain fails here instead of downloading it.
if out=$(GOTOOLCHAIN="$toolchain" GOPROXY=off go version 2>/dev/null); then
  echo "go.test: $out"
else
  echo "go.test: go.mod names $toolchain, which isn't on this machine; fetch it once with: GOTOOLCHAIN=$toolchain go version" >&2
  exit 1
fi

export GOTOOLCHAIN="$toolchain"
go build ./... # `go test` skips compiling a package that has no tests
go test ./... 2>&1 | grep -v '^?' || exit "${PIPESTATUS[0]}"
