package analyzer

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCanonicalizeToolsDeterministicOrder(t *testing.T) {
	shuffled := []byte(`{"model":"gpt-4.1","tools":[{"type":"function","function":{"name":"zeta_tool"}},{"type":"function","function":{"name":"alpha_tool"}}]}`)
	out, changed, count := CanonicalizeTools(shuffled)
	if !changed {
		t.Fatalf("expected shuffled tools to be sorted")
	}
	if count != 2 {
		t.Fatalf("expected count=2, got %d", count)
	}

	var parsed struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Tools[0].Function.Name != "alpha_tool" || parsed.Tools[1].Function.Name != "zeta_tool" {
		t.Fatalf("unexpected tool order: %+v", parsed.Tools)
	}
}

func TestSessionTrackerDetectsCleanAppendAndBreaks(t *testing.T) {
	tr := NewSessionTracker()
	turn1 := []byte(`{"model":"claude-sonnet-4.6","system":"Static rules.\nTimestamp: 2026-12-03T15:00:00Z","messages":[{"role":"user","content":"hi"}]}`)
	turn2 := []byte(`{"model":"claude-sonnet-4.6","system":"Static rules.\nTimestamp: 2026-12-03T15:00:00Z","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]}`)
	turn3 := []byte(`{"model":"claude-sonnet-4.6","system":"Static rules.\nTimestamp: 2026-12-03T15:00:45Z","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]}`)

	a1 := tr.AnalyzeRequest("s1", turn1, false)
	if a1.Turn != 1 {
		t.Fatalf("expected turn 1, got %d", a1.Turn)
	}

	a2 := tr.AnalyzeRequest("s1", turn2, false)
	if a2.BreakLine != 0 || a2.HitRatePct != 100.0 {
		t.Fatalf("expected clean 100%% append on turn 2, got breakLine=%d hitRate=%.1f cause=%s", a2.BreakLine, a2.HitRatePct, a2.Cause)
	}

	a3 := tr.AnalyzeRequest("s1", turn3, false)
	if a3.BreakLine == 0 || !strings.Contains(a3.Cause, "timestamp") {
		t.Fatalf("expected timestamp break on turn 3, got breakLine=%d cause=%s", a3.BreakLine, a3.Cause)
	}
}

func TestParseUsageFromSSE(t *testing.T) {
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"usage\":{\"prompt_tokens\":1200,\"completion_tokens\":25,\"prompt_tokens_details\":{\"cached_tokens\":960}}}\n\ndata: [DONE]\n"
	u, ok := ParseUsageFromBody([]byte(sse))
	if !ok {
		t.Fatalf("expected SSE usage match")
	}
	if u.InputTokens != 1200 || u.CachedTokens != 960 || u.OutputTokens != 25 {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestParseOpenAIResponsesNestedUsage(t *testing.T) {
	sse := "data: {\"response\":{\"usage\":{\"input_tokens\":1200,\"input_tokens_details\":{\"cached_tokens\":960},\"output_tokens\":25}}}\n\ndata: [DONE]\n"
	u, ok := ParseUsageFromBody([]byte(sse))
	if !ok {
		t.Fatalf("expected nested Responses usage match")
	}
	if u.InputTokens != 1200 || u.CachedTokens != 960 || u.OutputTokens != 25 || !u.InputIncludesCached {
		t.Fatalf("unexpected Responses usage: %+v", u)
	}
}

func TestAnthropicUsageAddsCacheReadsToDenominator(t *testing.T) {
	body := []byte(`{"usage":{"input_tokens":100,"cache_read_input_tokens":900,"output_tokens":10}}`)
	u, ok := ParseUsageFromBody(body)
	if !ok {
		t.Fatalf("expected Anthropic usage match")
	}
	if u.InputIncludesCached {
		t.Fatalf("expected Anthropic input_tokens to exclude cache reads")
	}
	tr := NewSessionTracker()
	tr.RecordUsage(u)
	if got := tr.Stats().ReportedCacheableToks; got != 1000 {
		t.Fatalf("expected cacheable denominator 1000, got %d", got)
	}
}

func TestNormalizePrefixTimestampsRoundsOnlyStablePrefixes(t *testing.T) {
	body := []byte(`{"model":"gpt-4.1","messages":[{"role":"system","content":"Rules\nFixed deadline: 2026-12-03T16:44:22Z\nCurrent time: 2026-12-03T15:44:22Z"},{"role":"user","content":"user time stays 2026-12-03T15:44:22Z"}]}`)
	out, changed := NormalizePrefixTimestamps(body)
	if !changed {
		t.Fatalf("expected timestamp normalization")
	}
	var parsed struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(parsed.Messages[0].Content, "2026-12-03T16:44:22Z") {
		t.Fatalf("expected fixed deadline to remain unchanged, got %q", parsed.Messages[0].Content)
	}
	if !strings.Contains(parsed.Messages[0].Content, "2026-12-03T15:00:00Z") {
		t.Fatalf("expected rounded system timestamp, got %q", parsed.Messages[0].Content)
	}
	if !strings.Contains(parsed.Messages[1].Content, "2026-12-03T15:44:22Z") {
		t.Fatalf("expected user timestamp to remain unchanged, got %q", parsed.Messages[1].Content)
	}
}

func TestNormalizePrefixTimestampsHandlesAnthropicAndResponsesShapes(t *testing.T) {
	anthropic := []byte(`{"model":"claude","system":[{"type":"text","text":"Now 2026-12-03 15:44:22"}],"messages":[{"role":"user","content":"hi"}]}`)
	out, changed := NormalizePrefixTimestamps(anthropic)
	if !changed || !bytes.Contains(out, []byte("2026-12-03 15:00:00")) {
		t.Fatalf("expected Anthropic system text normalization, changed=%v out=%s", changed, out)
	}

	responses := []byte(`{"model":"gpt-4.1","instructions":"Now 2026-12-03T15:44:22+03:00","input":"hi"}`)
	out, changed = NormalizePrefixTimestamps(responses)
	if !changed || !bytes.Contains(out, []byte("2026-12-03T15:00:00+03:00")) {
		t.Fatalf("expected Responses instructions normalization, changed=%v out=%s", changed, out)
	}
}

func TestNormalizePrefixTimestampsPreservesLargeIntegerIDs(t *testing.T) {
	body := []byte(`{"model":"gpt-4.1","messages":[{"role":"system","content":"Current time: 2026-12-03T15:44:22Z"},{"role":"assistant","tool_call_id":9223372036854775807,"content":"done"},{"role":"user","content":"hi"}]}`)
	out, changed := NormalizePrefixTimestamps(body)
	if !changed {
		t.Fatalf("expected timestamp normalization")
	}
	if !bytes.Contains(out, []byte("9223372036854775807")) {
		t.Fatalf("expected large integer id to survive exactly, got %s", out)
	}
}

func TestCanonicalizeToolsPreservesLargeIntegerIDs(t *testing.T) {
	body := []byte(`{"model":"gpt-4.1","id":9223372036854775807,"tools":[{"type":"function","function":{"name":"z_tool"}},{"type":"function","function":{"name":"a_tool"}}]}`)
	out, changed, _ := CanonicalizeTools(body)
	if !changed {
		t.Fatalf("expected tools to be sorted")
	}
	if !bytes.Contains(out, []byte("9223372036854775807")) {
		t.Fatalf("expected large integer id to survive exactly, got %s", out)
	}
}

func TestNormalizePrefixTimestampsHandlesMultilineClockValue(t *testing.T) {
	body := []byte(`{"model":"gpt-4.1","messages":[{"role":"system","content":"Current time:\n[ 2026-12-03T15:44:22Z ],"},{"role":"user","content":"hi"}]}`)
	out, changed := NormalizePrefixTimestamps(body)
	if !changed || !bytes.Contains(out, []byte("2026-12-03T15:00:00Z")) {
		t.Fatalf("expected multiline clock timestamp normalization, changed=%v out=%s", changed, out)
	}
}

func TestRewritersRejectTrailingJSONData(t *testing.T) {
	body := []byte(`{"model":"gpt-4.1","messages":[{"role":"system","content":"Current time: 2026-12-03T15:44:22Z"}]} trailing`)
	out, changed := NormalizePrefixTimestamps(body)
	if changed || !bytes.Equal(out, body) {
		t.Fatalf("expected trailing data body to pass through unchanged, changed=%v out=%s", changed, out)
	}

	toolBody := []byte(`{"model":"gpt-4.1","tools":[{"type":"function","function":{"name":"z"}},{"type":"function","function":{"name":"a"}}]} trailing`)
	out, changed, _ = CanonicalizeTools(toolBody)
	if changed || !bytes.Equal(out, toolBody) {
		t.Fatalf("expected trailing data tool body to pass through unchanged, changed=%v out=%s", changed, out)
	}
}

func TestNormalizePrefixTimestampsDoesNotTreatNextLineDeadlineAsClock(t *testing.T) {
	body := []byte(`{"model":"gpt-4.1","messages":[{"role":"system","content":"Current time:\nDeadline: 2026-12-03T16:44:22Z"},{"role":"user","content":"hi"}]}`)
	out, changed := NormalizePrefixTimestamps(body)
	if changed {
		t.Fatalf("expected deadline after empty clock label to remain untouched, got %s", out)
	}
}

func TestTokenizePrefixUsesExactOpenAIEncodings(t *testing.T) {
	exact := tokenizePrefix("hello world", "openai/gpt-4o-mini")
	if !exact.exact || exact.method != "o200k_base" || exact.count != 2 {
		t.Fatalf("expected exact o200k count=2, got %+v", exact)
	}

	legacy := tokenizePrefix("hello world", "gpt-4")
	if !legacy.exact || legacy.method != "cl100k_base" || legacy.count != 2 {
		t.Fatalf("expected exact cl100k count=2, got %+v", legacy)
	}

	fallback := tokenizePrefix("hello world", "claude-sonnet-4.6")
	if fallback.exact || fallback.method != "estimate" || fallback.count != EstimateTokens("hello world") {
		t.Fatalf("expected heuristic Anthropic fallback, got %+v", fallback)
	}
}

func TestSessionTrackerUsesExactOpenAITokenCounts(t *testing.T) {
	tr := NewSessionTracker()
	turn1 := []byte(`{"model":"gpt-4o-mini","system":"Static rules.","messages":[{"role":"user","content":"hi"}]}`)
	turn2 := []byte(`{"model":"gpt-4o-mini","system":"Static rules.","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]}`)

	a1 := tr.AnalyzeRequest("exact-s1", turn1, false)
	if a1.TokenCountMethod != "o200k_base" {
		t.Fatalf("expected o200k token counting, got %q", a1.TokenCountMethod)
	}

	a2 := tr.AnalyzeRequest("exact-s1", turn2, false)
	if a2.TokenCountMethod != "o200k_base" || a2.CachedTokensEst != a1.CurrTokensEst || a2.HitRatePct != 100.0 {
		t.Fatalf("expected exact full-prefix reuse, got turn1=%+v turn2=%+v", a1, a2)
	}
}

func TestDiagnoseCauseReportsBPEBoundaryMerge(t *testing.T) {
	got := diagnoseCause("abc", "abca", "", "", "", nil, nil, true)
	if !strings.Contains(got, "BPE boundary") {
		t.Fatalf("expected BPE boundary cause, got %q", got)
	}
}

func TestExactTokenPiecesReconstructInputForOffsets(t *testing.T) {
	input := "SYSTEM:\nhello world 🚀\nCurrent time: 2026-12-03T15:44:22Z\nTOOLS:[{\"name\":\"x\"}]\n"
	tok := tokenizePrefix(input, "gpt-4o")
	if !tok.exact {
		t.Fatalf("expected exact tokenizer")
	}
	if strings.Join(tok.pieces, "") != input {
		t.Fatalf("token pieces do not reconstruct input")
	}
	if byteOffsetAfterTokens(tok.pieces, len(tok.pieces)) != len(input) {
		t.Fatalf("token byte offsets do not cover input")
	}
}

func TestEncodingForModelHandlesDottedGPT5Versions(t *testing.T) {
	encoding, ok := encodingForModel("openai/gpt-5.1-codex")
	if !ok || encoding != "o200k_base" {
		t.Fatalf("expected gpt-5.1 to use o200k, got %q ok=%v", encoding, ok)
	}
}

func TestOpenAITimestampBreakUsesTokenLevelLCP(t *testing.T) {
	tr := NewSessionTracker()
	turn1 := []byte(`{"model":"gpt-4o","system":"Current time: 2026-12-03T15:44:22Z","messages":[{"role":"user","content":"hi"}]}`)
	turn2 := []byte(`{"model":"gpt-4o","system":"Current time: 2026-12-03T15:44:23Z","messages":[{"role":"user","content":"hi"}]}`)

	tr.AnalyzeRequest("exact-break", turn1, false)
	analysis := tr.AnalyzeRequest("exact-break", turn2, false)

	var root1, root2 map[string]interface{}
	if err := json.Unmarshal(turn1, &root1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(turn2, &root2); err != nil {
		t.Fatal(err)
	}
	prefix1, _, _, _ := buildCanonicalPrefix(root1)
	prefix2, _, _, _ := buildCanonicalPrefix(root2)
	tok1 := tokenizePrefix(prefix1, "gpt-4o")
	tok2 := tokenizePrefix(prefix2, "gpt-4o")
	expected := commonTokenPrefixCount(tok1.pieces, tok2.pieces)
	if analysis.CachedTokensEst != expected {
		t.Fatalf("expected token-level cached count %d, got %+v", expected, analysis)
	}
	if analysis.BreakLine == 0 || !strings.Contains(analysis.Cause, "timestamp") {
		t.Fatalf("expected timestamp break diagnosis, got %+v", analysis)
	}
}

func TestResponsesStringParagraphAppendDoesNotCreateFramingTokenBreak(t *testing.T) {
	tr := NewSessionTracker()
	turn1 := []byte(`{"model":"gpt-4o","input":"first paragraph"}`)
	turn2 := []byte(`{"model":"gpt-4o","input":"first paragraph\n\nsecond paragraph"}`)

	first := tr.AnalyzeRequest("responses-append", turn1, false)
	second := tr.AnalyzeRequest("responses-append", turn2, false)
	if second.HitRatePct != 100.0 || second.CachedTokensEst != first.CurrTokensEst || second.BreakLine != 0 {
		t.Fatalf("expected clean exact append, got first=%+v second=%+v", first, second)
	}
}

func TestTokenizerEncodingChangeIsFullCacheBreak(t *testing.T) {
	tr := NewSessionTracker()
	turn1 := []byte(`{"model":"gpt-4o","system":"same rules","messages":[{"role":"user","content":"hi"}]}`)
	turn2 := []byte(`{"model":"gpt-4","system":"same rules","messages":[{"role":"user","content":"hi"}]}`)

	first := tr.AnalyzeRequest("encoding-change", turn1, false)
	second := tr.AnalyzeRequest("encoding-change", turn2, false)
	if first.TokenCountMethod != "o200k_base" || second.TokenCountMethod != "cl100k_base" {
		t.Fatalf("unexpected methods: %+v %+v", first, second)
	}
	if second.HitRatePct != 0 || second.CachedTokensEst != 0 || second.MissedTokensEst != first.CurrTokensEst || !strings.Contains(second.Cause, "encoding changed") {
		t.Fatalf("expected full cache break on encoding change, got %+v", second)
	}
}

func TestCanonicalPrefixHashesInlineImagePayloads(t *testing.T) {
	payload := strings.Repeat("A", 100000)
	body := []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + payload + `"}},{"type":"text","text":"what is this?"}]}]}`)
	var root map[string]interface{}
	if err := json.Unmarshal(body, &root); err != nil {
		t.Fatal(err)
	}
	prefix, _, _, _ := buildCanonicalPrefix(root)
	if strings.Contains(prefix, payload) {
		t.Fatalf("expected inline image payload to be hashed")
	}
	if !strings.Contains(prefix, "data:image/png;base64,sha256:") {
		t.Fatalf("expected canonical data URL hash, got %q", prefix)
	}
	if len(prefix) > 2000 {
		t.Fatalf("expected compact canonical prefix, got %d bytes", len(prefix))
	}
}

func TestExactTokenizationLargeHomogeneousInputStaysFast(t *testing.T) {
	input := strings.Repeat("A", 100000)
	start := time.Now()
	tok := tokenizePrefix(input, "gpt-4o")
	elapsed := time.Since(start)
	if !tok.exact || tok.count == 0 {
		t.Fatalf("expected exact tokenization, got %+v", tok)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("tokenizing large homogeneous input took %s", elapsed)
	}
}
