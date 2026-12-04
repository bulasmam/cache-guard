# cache-guard — Static Go Reverse Proxy for LLM KV Prompt Caching

[![Go Static Binary](https://img.shields.io/badge/Go-static%20binary-9af8ac.svg)](#why-cache-guard)
[![License: MIT](https://img.shields.io/badge/License-MIT-9af8ac.svg)](LICENSE)
[![Latency](https://img.shields.io/badge/SSE-FlushInterval%20-1%20Streaming-2c593b.svg)](#architecture)

> **Stop guessing why your multi-turn agent bills exploded.** `cache-guard` sits on `localhost:8787`, catches live KV prompt-cache breaks between turns (timestamps, UUIDs, shuffled tool schemas), and optionally auto-sorts `tools[]` (`--fix-tools`) or stabilizes volatile prefix timestamps (`--fix-timestamps`) before requests reach OpenAI, Anthropic, or OpenRouter.

```text
[Claude Code / Cursor / Codex]  ──>  http://127.0.0.1:8787  ──>  OpenAI / Anthropic / OpenRouter
                                             │
                                             ├─ Compares Turn N-1 vs Turn N at exact BPE token granularity
                                             ├─ Flags break line + cause (timestamp / UUID / tool drift)
                                             ├─ Optional --fix-tools sorts tools[] deterministically
                                             ├─ Optional --fix-timestamps rounds prefix timestamps hourly
                                             └─ Exposes live metrics at GET /_cacheguard/stats
```

## Instant 5-Second Demo

```bash
git clone https://github.com/bulasmam/cache-guard.git
cd cache-guard
go run ./cmd/cache-guard demo
```

## One-Line Setup with Real Coding Agents

Install directly with Go:

```bash
go install github.com/bulasmam/cache-guard/cmd/cache-guard@latest
```

Or download a prebuilt static binary for Linux, macOS, or Windows from [GitHub Releases](https://github.com/bulasmam/cache-guard/releases). Linux/macOS example:

```bash
os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
[ "$arch" = x86_64 ] && arch=amd64
[ "$arch" = aarch64 ] && arch=arm64
curl -fsSL "https://github.com/bulasmam/cache-guard/releases/latest/download/cache-guard-${os}-${arch}.tar.gz" | tar -xz
mkdir -p "$HOME/.local/bin"
install -m 0755 "cache-guard-${os}-${arch}/cache-guard" "$HOME/.local/bin/cache-guard"
cache-guard version
```

Then run the proxy:

```bash
cache-guard serve --port 8787 --fix-tools

# Optional live terminal dashboard (aggregate stats + recent cache breaks)
cache-guard serve --port 8787 --fix-tools --tui

# Optional: also stabilize volatile system-prompt timestamps (hourly granularity)
cache-guard serve --port 8787 --fix-tools --fix-timestamps
```

Then point any agent CLI or SDK to `http://127.0.0.1:8787`:

```bash
# Claude Code / Anthropic SDK
ANTHROPIC_BASE_URL=http://127.0.0.1:8787 claude

# OpenAI / Codex CLI
OPENAI_BASE_URL=http://127.0.0.1:8787/v1 codex

# Live JSON telemetry endpoint
curl http://127.0.0.1:8787/_cacheguard/stats
```

## Features

- **Exact BPE Token Diffing:** Uses embedded `o200k_base` / `cl100k_base` tokenizers for OpenAI-family models and compares turns by token prefix rather than characters, catching mutations that invalidate a partially reused token. Anthropic/unknown models keep the length-based heuristic because Anthropic does not publish an exact public tokenizer; `token_count_method` in telemetry says which path was used.
- **Zero Runtime Dependencies:** Ships as one static binary with tokenizer vocabularies embedded; no model files, tokenizer downloads, or external services are needed at runtime.
- **Unbuffered Token Streaming:** Configured with `FlushInterval: -1` so SSE responses stream token-by-token without buffering delay while sniffing `usage` frames asynchronously.
- **Active Cache Repair (`--fix-tools`):** Deterministically sorts `tools[]` by function/tool name across OpenAI & Anthropic formats and canonicalizes JSON key ordering so dynamic MCP tool discovery never invalidates downstream KV prefixes.
- **Live Terminal Dashboard (`--tui`):** Zero-dependency ANSI dashboard with aggregate cache telemetry, provider-reported hit ratio, estimated waste, and the most recent break causes; automatically falls back to per-turn logs when stderr is not a TTY.
- **Timestamp Stabilization (`--fix-timestamps`):** Rounds date-time strings on dynamic clock lines (`current time`, `timestamp`, `now`, `today`, server/system time) in stable `system` / `developer` / `instructions` prefixes to the hour while leaving fixed deadlines and user/assistant history untouched. It deliberately does **not** move timestamps into user-turn metadata: clients do not replay proxy-mutated copies of earlier turns, so that approach would create a new cache break on the next turn.
- **Multi-Provider Auto-Routing:** Automatically routes `/v1/messages` -> `api.anthropic.com`, `/api/v1/*` -> `openrouter.ai`, and `/v1/*` -> `api.openai.com` (or override with `--upstream`).

## Companion Browser Debugger

Want to inspect two captured Turn 1 / Turn 2 payloads side-by-side by exact `o200k_base` / `cl100k_base` BPE token IDs without installing anything? Try [devpose.net/cache-diff](https://devpose.net/cache-diff) (part of [bulasmam/devpose](https://github.com/bulasmam/devpose)).

## Cutting a Release

Maintainers can publish cross-platform binaries by pushing a semver tag from `main`:

```bash
git tag v0.2.0 origin/main
git push origin v0.2.0
```

The [Release workflow](.github/workflows/release.yml) verifies the repo, builds static Linux/macOS/Windows binaries for `amd64` and `arm64`, generates `SHA256SUMS`, and creates or updates the GitHub Release for that tag.

## License

[MIT](LICENSE)
