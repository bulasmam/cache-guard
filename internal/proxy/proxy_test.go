package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bulasmam/cache-guard/internal/analyzer"
)

func TestProxyForwardsSortsToolsAndExposesStats(t *testing.T) {
	var upstreamSeenBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamSeenBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"usage\":{\"prompt_tokens\":500,\"prompt_tokens_details\":{\"cached_tokens\":400}}}\n\ndata: [DONE]\n")
	}))
	defer upstream.Close()

	tracker := analyzer.NewSessionTracker()
	srv := httptest.NewServer(NewHandler(Config{
		FixTools:    true,
		UpstreamURL: upstream.URL,
		Tracker:     tracker,
	}))
	defer srv.Close()

	payload := []byte(`{"model":"gpt-4.1","tools":[{"type":"function","function":{"name":"z_tool"}},{"type":"function","function":{"name":"a_tool"}}],"messages":[{"role":"user","content":"test"}]}`)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Cache-Guard-Session", "proxy-test")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if !strings.Contains(string(bodyBytes), "[DONE]") {
		t.Fatalf("expected SSE response passthrough, got %s", string(bodyBytes))
	}
	if resp.Header.Get("X-Cache-Guard-Tools-Sorted") != "true" {
		t.Fatalf("expected X-Cache-Guard-Tools-Sorted=true header")
	}

	var forwarded struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(upstreamSeenBody, &forwarded); err != nil {
		t.Fatal(err)
	}
	if forwarded.Tools[0].Function.Name != "a_tool" {
		t.Fatalf("expected sorted first tool to be a_tool, got %s", forwarded.Tools[0].Function.Name)
	}

	statsResp, err := http.Get(srv.URL + "/_cacheguard/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer statsResp.Body.Close()
	var stats analyzer.AggregateStats
	if err := json.NewDecoder(statsResp.Body).Decode(&stats); err != nil {
		t.Fatal(err)
	}
	if stats.Requests != 1 || stats.ToolsSortedCount != 1 || stats.ReportedCachedToks != 400 {
		t.Fatalf("unexpected aggregate stats: %+v", stats)
	}
}

func TestProxyNormalizesPrefixTimestampsBeforeForwarding(t *testing.T) {
	var upstreamSeenBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamSeenBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":10}}`)
	}))
	defer upstream.Close()

	srv := httptest.NewServer(NewHandler(Config{
		FixTimestamps: true,
		UpstreamURL:   upstream.URL,
		Tracker:       analyzer.NewSessionTracker(),
	}))
	defer srv.Close()

	payload := []byte(`{"model":"gpt-4.1","messages":[{"role":"system","content":"Now 2026-12-03T15:44:22Z"},{"role":"user","content":"hi"}]}`)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.Header.Get("X-Cache-Guard-Timestamps-Normalized") != "true" {
		t.Fatalf("expected timestamp normalization header")
	}
	if !bytes.Contains(upstreamSeenBody, []byte("2026-12-03T15:00:00Z")) {
		t.Fatalf("expected rounded timestamp upstream, got %s", upstreamSeenBody)
	}
}
