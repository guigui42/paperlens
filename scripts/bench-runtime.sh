#!/usr/bin/env bash
# Runtime topology benchmark (measurement only, synthetic demo archive, real
# Copilot inference). Usage:
#   COPILOT_GITHUB_TOKEN=... scripts/bench-runtime.sh OUT_DIR ITERATIONS "VARIANTS" "BENCH ARGS"
# VARIANTS are image:label pairs, e.g. "paperlens-bench:v1:v1 paperlens-bench:v2:shared".
set -euo pipefail
out="${1:?output directory}"
iterations="${2:-1}"
variants="${3:-paperlens-bench:v1:v1 paperlens-bench:v2:shared paperlens-bench:v2:spawned}"
args="${4:--rounds 2}"
: "${COPILOT_GITHUB_TOKEN:?set COPILOT_GITHUB_TOKEN}"
mkdir -p "$out"
for ((i = 1; i <= iterations; i++)); do
  for v in $variants; do
    image="${v%:*}"
    label="${v##*:}"
    name="paperlens-bench-$label-$$"
    # shellcheck disable=SC2086
    docker run --rm --name "$name" --read-only --cap-drop ALL --security-opt no-new-privileges:true \
      --memory 2g --pids-limit 256 \
      --tmpfs /tmp:noexec,nosuid,nodev,size=256m,uid=10001,gid=10001,mode=700 \
      --tmpfs /runtime:exec,nosuid,nodev,size=1g,uid=10001,gid=10001,mode=700 \
      -e COPILOT_GITHUB_TOKEN -e COPILOT_MODEL="${COPILOT_MODEL:-gpt-6-luna}" \
      -e COPILOT_REASONING_EFFORT="${COPILOT_REASONING_EFFORT:-low}" \
      --entrypoint paperlens-bench "$image" -label "$label" $args \
      | tail -1 | tee -a "$out/summary.jsonl"
  done
done
