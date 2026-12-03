#!/usr/bin/env bash
# Credential-free remote-mode tests against the official copilot-runtime
# server, pinned to the runtime version the image bundles and verified
# against the release SHA256SUMS.txt.
set -euo pipefail
cd "$(dirname "$0")/.."
version="$(sed -n 's/.*io\.paperlens\.copilot-runtime\.version="\([0-9.]*\)".*/\1/p' Dockerfile)"
test -n "$version"
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) platform=linux-x64 ;;
  Linux-aarch64) platform=linux-arm64 ;;
  Darwin-arm64) platform=darwin-arm64 ;;
  Darwin-x86_64) platform=darwin-x64 ;;
  *) echo "unsupported platform" >&2; exit 2 ;;
esac
work="$(mktemp -d)"
server_pid=""
cleanup() {
  if test -n "$server_pid"; then kill "$server_pid" 2>/dev/null || true; fi
  rm -rf "$work"
}
trap cleanup EXIT
asset="github-copilot-${version}-${platform}.tgz"
base="https://github.com/github/copilot-cli/releases/download/v${version}"
curl --fail --silent --show-error --location --output "$work/$asset" "$base/$asset"
curl --fail --silent --show-error --location --output "$work/SHA256SUMS.txt" "$base/SHA256SUMS.txt"
if command -v sha256sum >/dev/null; then sum=(sha256sum); else sum=(shasum -a 256); fi
(cd "$work" && grep " ${asset}\$" SHA256SUMS.txt | "${sum[@]}" -c -)
tar -xzf "$work/$asset" -C "$work"
bin="$work/package/prebuilds/$platform/copilot-runtime"
test -x "$bin"

PAPERLENS_TEST_RUNTIME_SERVER="$bin" go test -race -count=1 -run 'RemoteRuntime' -v ./internal/copilot

# The CLI command an operator runs, against a server started like production
# (loopback here, connection token required, no GitHub credential).
port=43219
token="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
printf '%s\n' "$token" > "$work/token"
chmod 600 "$work/token"
mkdir "$work/home"
env -i PATH=/usr/bin:/bin HOME="$work/home" COPILOT_HOME="$work/home" COPILOT_CONNECTION_TOKEN="$token" \
  "$bin" --server --host 127.0.0.1 --port "$port" --session-idle-timeout 300 --log-level error \
  --no-auto-update --no-auto-login --auth-token-env COPILOT_GITHUB_TOKEN &
server_pid=$!
for ((attempt=0; attempt<30; attempt++)); do
  if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then break; fi
  sleep 1
done
check="$(PAPERLENS_COPILOT_RUNTIME_ADDR="127.0.0.1:$port" PAPERLENS_COPILOT_RUNTIME_TOKEN_FILE="$work/token" go run ./cmd/paperlens runtime-check)"
printf '%s\n' "$check"
grep -Fq "Copilot runtime ${version} at 127.0.0.1:${port}:" <<< "$check"
printf 'wrong\n' > "$work/wrong"
if PAPERLENS_COPILOT_RUNTIME_ADDR="127.0.0.1:$port" PAPERLENS_COPILOT_RUNTIME_TOKEN_FILE="$work/wrong" go run ./cmd/paperlens runtime-check 2>/dev/null; then
  echo "runtime-check accepted a wrong connection token" >&2
  exit 1
fi
echo "remote runtime lifecycle, failure recovery and runtime-check passed against copilot-runtime ${version}"
