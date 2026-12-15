#!/usr/bin/env bash
set -euo pipefail

mode="${1:---all}"

check_host_paths() {
	local matches
	matches="$(git grep -nE '(/Users/|/home/|/Desktop/)' -- '*.go' '*.py' || true)"
	if [[ -n "${matches}" ]]; then
		echo "ERROR: hardcoded host path(s) found in Go/Python source or tests:" >&2
		echo "${matches}" >&2
		echo "Use t.TempDir() or an opt-in environment variable (e.g. FUSIONN_POSITION_RECORD_DIR) instead." >&2
		return 1
	fi
}

run_test() {
	check_host_paths
	go build -v ./...
	go test -race ./...
	python3 -B -m unittest discover -s services/word-align -p '*_test.py'
}

run_lint() {
	if ! command -v golangci-lint >/dev/null 2>&1; then
		local gopath_bin
		gopath_bin="$(go env GOPATH)/bin"
		if [[ -d "${gopath_bin}" ]]; then
			export PATH="${gopath_bin}:${PATH}"
		fi
	fi
	if ! command -v golangci-lint >/dev/null 2>&1; then
		echo "ERROR: golangci-lint not found; install with: make tools" >&2
		return 1
	fi
	golangci-lint run ./...
}

case "${mode}" in
	--all)
		run_lint
		run_test
		;;
	--test)
		run_test
		;;
	--lint)
		run_lint
		;;
	*)
		echo "Usage: $0 [--all|--test|--lint]" >&2
		exit 2
		;;
esac
