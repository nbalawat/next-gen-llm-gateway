#!/usr/bin/env bash
# End-to-end demo of the LLM gateway running locally.
#
# Requires at least one real provider:
#   ANTHROPIC_API_KEY=sk-...   for Anthropic
#   OPENAI_API_KEY=sk-...      for OpenAI
#   GEMINI_API_KEY=...         for Gemini
#   OLLAMA_HOST=http://...     for a local Ollama server
#
# The demo picks "local-only" if Ollama is reachable, otherwise the
# first concrete model alias from the active provider list.

set -eu
# Tolerate SIGPIPE from `| head -N` truncation of streaming responses.
set +o pipefail

PORT="${PORT:-18080}"
BIN="${BIN:-./bin/llm-gateway}"

if [[ ! -x "${BIN}" ]]; then
  echo "Binary not found at ${BIN}. Run 'make build' first." >&2
  exit 1
fi

"${BIN}" -addr ":${PORT}" > /tmp/llm-gateway.log 2>&1 &
PID=$!
trap "kill ${PID} 2>/dev/null || true; wait ${PID} 2>/dev/null || true" EXIT

# Wait for healthz.
for i in $(seq 1 50); do
  if curl -sf "http://localhost:${PORT}/healthz" >/dev/null; then
    break
  fi
  sleep 0.1
done

echo "=== /v1/registry ==="
REGISTRY=$(curl -s "http://localhost:${PORT}/v1/registry")
echo "${REGISTRY}" | python3 -m json.tool
echo

# Pick a model to exercise. Prefer fast-chat alias if available;
# otherwise fall back to the first listed alias.
MODEL=$(echo "${REGISTRY}" | python3 -c "import json,sys; d=json.load(sys.stdin); a=d.get('aliases',[]); print('fast-chat' if 'fast-chat' in a else (a[0] if a else ''))")
if [[ -z "${MODEL}" ]]; then
  echo "No providers configured. Set ANTHROPIC_API_KEY / OPENAI_API_KEY / GEMINI_API_KEY or run Ollama." >&2
  exit 1
fi
echo "Using model alias: ${MODEL}"
echo

echo "=== Anthropic-format /v1/messages (non-streaming) ==="
curl -s -X POST "http://localhost:${PORT}/v1/messages" \
  -H 'content-type: application/json' \
  -d "{\"model\":\"${MODEL}\",\"messages\":[{\"role\":\"user\",\"content\":\"Reply with the single word: OK\"}],\"max_tokens\":16}" \
  | python3 -m json.tool
echo

echo "=== Anthropic-format /v1/messages (streaming, first 12 frames) ==="
curl -s -N -X POST "http://localhost:${PORT}/v1/messages" \
  -H 'content-type: application/json' \
  -d "{\"model\":\"${MODEL}\",\"messages\":[{\"role\":\"user\",\"content\":\"Reply with one short sentence.\"}],\"max_tokens\":32,\"stream\":true}" | head -12
echo

echo "=== OpenAI-format /v1/chat/completions (non-streaming) ==="
curl -s -X POST "http://localhost:${PORT}/v1/chat/completions" \
  -H 'content-type: application/json' \
  -d "{\"model\":\"${MODEL}\",\"messages\":[{\"role\":\"user\",\"content\":\"Reply with the single word: OK\"}]}" \
  | python3 -m json.tool
echo

# Capability mismatch demo: pick a model whose declared capability set
# is known to lack vision, then submit a vision request.
echo "=== Capability mismatch (vision requested against text-only-known model) ==="
TEXTMODEL=$(echo "${REGISTRY}" | python3 -c "import json,sys; d=json.load(sys.stdin); a=d.get('aliases',[]); cand=[m for m in a if m in ('llama3.1','gemini-2.5-flash','claude-haiku-4-5','gpt-4o-mini')]; print(cand[0] if cand else (a[0] if a else ''))")
echo "HTTP $(curl -s -o /dev/null -w "%{http_code}" -X POST "http://localhost:${PORT}/v1/messages" \
  -H 'content-type: application/json' \
  -d "{\"model\":\"${TEXTMODEL}\",\"messages\":[{\"role\":\"user\",\"content\":[{\"type\":\"image\",\"source\":{\"type\":\"url\",\"url\":\"https://x/y.png\"}}]}]}") expected 422 if model doesn't declare vision"

echo
echo "=== /v1/audit (hash-chained audit log) ==="
curl -s "http://localhost:${PORT}/v1/audit" | head -5
