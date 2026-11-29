#!/usr/bin/env bash
# Start a local CPU model for the supplied end-to-end harness command.
set -euo pipefail
if (( $# == 0 )); then
  echo "Usage: bash tests/model/run.sh COMMAND [ARG ...]" >&2
  exit 2
fi

umask 077
scratch=$(mktemp -d)
server_pid=
metrics_pid=
cleanup() {
  if [[ -n "$metrics_pid" ]]; then
    kill "$metrics_pid" 2>/dev/null || true
    wait "$metrics_pid" 2>/dev/null || true
  fi
  if [[ -n "$server_pid" ]]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  rm -rf "$scratch"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

download() {
  curl --fail --silent --show-error --location --retry 3 --retry-all-errors \
    --connect-timeout 20 --max-time 600 --output "$2" "$1"
}

release=b12754
asset="llama-${release}-bin-ubuntu-x64.tar.gz"
release_api="https://api.github.com/repos/ggml-org/llama.cpp/releases/tags/$release"
download "$release_api" "$scratch/release.json"
digest=$(jq -er --arg asset "$asset" '.assets[] | select(.name == $asset) | .digest | select(test("^sha256:[a-f0-9]{64}$"))' "$scratch/release.json")
download "https://github.com/ggml-org/llama.cpp/releases/download/$release/$asset" "$scratch/$asset"
printf '%s  %s\n' "${digest#sha256:}" "$scratch/$asset" | sha256sum -c --status
tar -xzf "$scratch/$asset" -C "$scratch"
server=$(find "$scratch" -type f -name llama-server -print -quit)
test -x "$server"

model=Qwen3-4B-Instruct-2507-Q4_K_M.gguf
model_repo=lmstudio-community/Qwen3-4B-Instruct-2507-GGUF
model_sha=8cdb57cbb880d313736a9bc4e3d3d2485f145b5e19cf33783746e753e82641fc
download "https://huggingface.co/$model_repo/resolve/main/$model?download=true" "$scratch/$model"
printf '%s  %s\n' "$model_sha" "$scratch/$model" | sha256sum -c --status

export WORKTRAIL_MODEL_URL=http://127.0.0.1:18081/v1
export WORKTRAIL_MODEL_NAME=worktrail-local
LD_LIBRARY_PATH="$(dirname "$server"):${LD_LIBRARY_PATH:-}" "$server" \
  --model "$scratch/$model" --alias "$WORKTRAIL_MODEL_NAME" \
  --host 127.0.0.1 --port 18081 --ctx-size 32768 --parallel 1 \
  --metrics --n-predict 512 --jinja --temp 0 --seed 17 --no-webui >"$scratch/model.log" 2>&1 &
server_pid=$!
for ((attempt=0; attempt<120; attempt++)); do
  if ! kill -0 "$server_pid" 2>/dev/null; then
    # Startup logs precede any user or tool data.
    tail -n 15 "$scratch/model.log" >&2
    exit 1
  fi
  if curl --fail --silent --max-time 2 http://127.0.0.1:18081/health >/dev/null; then
    break
  fi
  sleep 1
done
curl --fail --silent --max-time 2 "$WORKTRAIL_MODEL_URL/models" | \
  jq -e --arg model "$WORKTRAIL_MODEL_NAME" 'any(.data[]; .id == $model)' >/dev/null
echo "Local llama.cpp $release is serving the checksum-verified Qwen3-4B-Instruct-2507 model."
# Print numeric counters only. Slot state, model logs and client output may contain prompts.
metrics() {
  curl -fsS --max-time 4 http://127.0.0.1:18081/metrics 2>/dev/null |
    awk -v elapsed="$SECONDS" '
      $1 ~ /^llamacpp:(prompt_tokens_total|tokens_predicted_total|requests_processing|requests_deferred|n_decode_total)$/ && $2 ~ /^[0-9.+eE-]+$/ {
        fields = fields " " $1 "=" $2
      }
      END { if (fields != "") print "Model elapsed_s=" elapsed fields }
    '
}
(while sleep 45; do metrics || true; done) &
metrics_pid=$!
result=0
timeout --signal=TERM --kill-after=15s 35m "$@" || result=$?
metrics || true
exit "$result"
