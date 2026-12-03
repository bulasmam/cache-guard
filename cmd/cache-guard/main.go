package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"syscall"

	"github.com/bulasmam/cache-guard/internal/analyzer"
	"github.com/bulasmam/cache-guard/internal/proxy"
)

const version = "0.1.0"

func printHelp() {
	fmt.Print(`cache-guard — Zero-dependency Go HTTP reverse proxy for LLM KV prompt-cache diagnostics & auto-fixing

Usage:
  cache-guard serve [options]
  cache-guard demo
  cache-guard version

Options:
  --port <port>        Listen port (default: 8787)
  --fix-tools          Deterministically sort tools[] before forwarding upstream
  --upstream <url>     Override single upstream URL (default: auto-routes /v1/messages -> Anthropic, /api/v1 -> OpenRouter, /v1/* -> OpenAI)
  -h, --help           Show help

Quickstart:
  ANTHROPIC_BASE_URL=http://127.0.0.1:8787 claude
  OPENAI_BASE_URL=http://127.0.0.1:8787/v1 codex
`)
}

func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	port := fs.Int("port", 8787, "listen port")
	fixTools := fs.Bool("fix-tools", false, "deterministically sort tools[] to preserve KV cache")
	upstream := fs.String("upstream", "", "override single upstream URL")
	_ = fs.Parse(args)

	tracker := analyzer.NewSessionTracker()
	handler := proxy.NewHandler(proxy.Config{
		FixTools:    *fixTools,
		UpstreamURL: *upstream,
		LogWriter:   os.Stderr,
		Tracker:     tracker,
	})

	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[cache-guard] failed to bind %s: %v\n", addr, err)
		return 1
	}

	fmt.Fprintf(os.Stderr, "\033[38;2;154;248;172m[cache-guard]\033[0m listening on http://%s (fix-tools=%v) · stats: http://%s/_cacheguard/stats\n", addr, *fixTools, addr)

	srv := &http.Server{Handler: handler}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		st := tracker.Stats()
		raw, _ := json.Marshal(st)
		fmt.Fprintf(os.Stderr, "\n[cache-guard summary] %s\n", string(raw))
		_ = srv.Close()
	}()

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "[cache-guard] server error: %v\n", err)
		return 1
	}
	return 0
}

func runDemo() int {
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		// Pretend upstream hits cache if tools are alphabetically ordered and no mutated timestamp is present
		cached := 820
		if bytes.Contains(body, []byte("2026-12-03T15:44:99Z")) {
			cached = 140
		}
		_, _ = fmt.Fprintf(w, `{"id":"chatcmpl-demo","usage":{"prompt_tokens":960,"completion_tokens":32,"prompt_tokens_details":{"cached_tokens":%d}}}`, cached)
	}))
	defer mockUpstream.Close()

	// Phase 1: Detection-only proxy (fix-tools=false)
	tracker := analyzer.NewSessionTracker()
	pNoFix := httptest.NewServer(proxy.NewHandler(proxy.Config{
		FixTools:    false,
		UpstreamURL: mockUpstream.URL,
		LogWriter:   os.Stderr,
		Tracker:     tracker,
	}))
	defer pNoFix.Close()

	fmt.Println("\033[38;2;154;248;172m=== cache-guard live 4-turn coding-agent replay ===\033[0m")

	postTurn := func(baseURL, sessID string, payload map[string]interface{}) {
		raw, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Cache-Guard-Session", sessID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			panic(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	toolsOrdered := []map[string]interface{}{
		{"type": "function", "function": map[string]interface{}{"name": "git_status"}},
		{"type": "function", "function": map[string]interface{}{"name": "read_file"}},
		{"type": "function", "function": map[string]interface{}{"name": "run_tests"}},
	}
	toolsShuffled := []map[string]interface{}{
		{"type": "function", "function": map[string]interface{}{"name": "run_tests"}},
		{"type": "function", "function": map[string]interface{}{"name": "git_status"}},
		{"type": "function", "function": map[string]interface{}{"name": "read_file"}},
	}

	sysStatic := "You are a senior repository engineer. Never fabricate test output or file paths. Always inspect git diff before committing."

	// Turn 1: Cold write
	postTurn(pNoFix.URL, "demo-detect-only", map[string]interface{}{
		"model": "claude-sonnet-4.6",
		"tools": toolsOrdered,
		"messages": []map[string]string{
			{"role": "system", "content": sysStatic},
			{"role": "user", "content": "Inspect routes.ts"},
		},
	})

	// Turn 2: Clean append -> HIT
	postTurn(pNoFix.URL, "demo-detect-only", map[string]interface{}{
		"model": "claude-sonnet-4.6",
		"tools": toolsOrdered,
		"messages": []map[string]string{
			{"role": "system", "content": sysStatic},
			{"role": "user", "content": "Inspect routes.ts"},
			{"role": "assistant", "content": "Found 11 tools."},
			{"role": "user", "content": "Run unit tests"},
		},
	})

	// Turn 3: Shuffled tool registration without --fix-tools -> CACHE BREAK
	postTurn(pNoFix.URL, "demo-detect-only", map[string]interface{}{
		"model": "claude-sonnet-4.6",
		"tools": toolsShuffled,
		"messages": []map[string]string{
			{"role": "system", "content": sysStatic},
			{"role": "user", "content": "Inspect routes.ts"},
			{"role": "assistant", "content": "Found 11 tools."},
			{"role": "user", "content": "Run unit tests"},
		},
	})

	// Phase 2: Same shuffled tool registration with --fix-tools enabled -> 100% CACHE PRESERVED!
	pWithFix := httptest.NewServer(proxy.NewHandler(proxy.Config{
		FixTools:    true,
		UpstreamURL: mockUpstream.URL,
		LogWriter:   os.Stderr,
		Tracker:     tracker,
	}))
	defer pWithFix.Close()

	postTurn(pWithFix.URL, "demo-auto-fix", map[string]interface{}{
		"model": "claude-sonnet-4.6",
		"tools": toolsOrdered,
		"messages": []map[string]string{
			{"role": "system", "content": sysStatic},
			{"role": "user", "content": "Inspect routes.ts"},
		},
	})

	postTurn(pWithFix.URL, "demo-auto-fix", map[string]interface{}{
		"model": "claude-sonnet-4.6",
		"tools": toolsShuffled,
		"messages": []map[string]string{
			{"role": "system", "content": sysStatic},
			{"role": "user", "content": "Inspect routes.ts"},
			{"role": "assistant", "content": "Found 11 tools."},
			{"role": "user", "content": "Run unit tests"},
		},
	})

	statsRaw, _ := json.MarshalIndent(tracker.Stats(), "", "  ")
	fmt.Printf("\n/_cacheguard/stats:\n%s\n", string(statsRaw))
	return 0
}

func main() {
	if len(os.Args) < 2 {
		os.Exit(runServe(nil))
	}
	sub := os.Args[1]
	switch sub {
	case "-h", "--help", "help":
		printHelp()
	case "version":
		fmt.Printf("cache-guard v%s\n", version)
	case "demo":
		os.Exit(runDemo())
	case "serve":
		os.Exit(runServe(os.Args[2:]))
	default:
		// Treat leading flags directly as serve options
		if sub[0] == '-' {
			os.Exit(runServe(os.Args[1:]))
		}
		printHelp()
		os.Exit(1)
	}
}
