# Run the Codex check with local model weights

On an Ubuntu x64 host, install the released Codex CLI used by the harness, build `bin/worktrail`, and install the Python Playwright package and Chromium. The runtime wrapper needs Bash, curl, jq, tar, sha256sum and GNU timeout. Allow several gigabytes of free disk and memory. It downloads a 2.5 GB model for each run.

```sh
bash tests/model/run.sh python3 tests/harness/codex_smoke.py \
  --local-model-url http://127.0.0.1:18081/v1 \
  --model worktrail-local --timeout 900
```

The wrapper starts a single CPU inference slot on loopback. The harness gives the released Codex CLI a project configured for Worktrail. A separate agent has recorded a fresh random marker in the workspace. The test requires a successful MCP brief call returning that marker, the marker in the agent’s answer, and an unchanged acknowledgement cursor. The CPU fixture limits the Codex base prompt and available tools while preserving normal project-instruction discovery. The base prompt contains no Worktrail instructions. The model chooses whether to call the briefing tool. The subscription mode uses the regular Codex prompt. This exercises one model, prompt and harness version. Provider credentials are unnecessary. Hosted-runner time and download bandwidth depend on the runner account.

The runtime is the Ubuntu CPU build of llama.cpp release b12754, verified against the release’s asset digest. Model bytes are pinned by SHA-256. The wrapper deletes the temporary downloads and private inference log on exit. [llama.cpp release](https://github.com/ggml-org/llama.cpp/releases/tag/b12754) · [Responses endpoint](https://github.com/ggml-org/llama.cpp/blob/b12754/tools/server/README.md) · [Qwen model and checksum](https://huggingface.co/lmstudio-community/Qwen3-4B-Instruct-2507-GGUF/blob/main/Qwen3-4B-Instruct-2507-Q4_K_M.gguf)

The Codex fixture declares the local model's direct-function capability in a temporary model catalog and disables deferred tool discovery for that session. The pinned llama.cpp Responses converter accepts flat function declarations and skips namespace declarations. A loopback adapter flattens the functions Codex exposes, forwards the request to llama.cpp, and restores namespaces on calls the model generates. Codex executes those calls against the project MCP server. The adapter forwards the actual tool result on the next model turn. The harness keeps the expected answer and Worktrail bearer token outside the adapter configuration. [llama.cpp Responses converter](https://github.com/ggml-org/llama.cpp/blob/b12754/tools/server/server-chat.cpp) · [Codex custom-provider tool discovery](https://github.com/openai/codex/issues/31750)
