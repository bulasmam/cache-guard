package analyzer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tiktoken-go/tokenizer"
)

// TurnAnalysis describes KV prefix comparison between the previous turn and the current turn.
type TurnAnalysis struct {
	AnalyzedAt         time.Time `json:"analyzed_at"`
	SessionID          string    `json:"session_id"`
	Turn               int       `json:"turn"`
	Model              string    `json:"model"`
	Provider           string    `json:"provider"`
	PrevTokensEst      int       `json:"prev_tokens_est"`
	CurrTokensEst      int       `json:"curr_tokens_est"`
	CachedTokensEst    int       `json:"cached_tokens_est"`
	MissedTokensEst    int       `json:"missed_tokens_est"`
	HitRatePct         float64   `json:"hit_rate_pct"`
	BreakLine          int       `json:"break_line,omitempty"`
	Cause              string    `json:"cause"`
	ToolsCanonicalized bool      `json:"tools_canonicalized"`
	ToolCount          int       `json:"tool_count"`
	WastedUSDPer10k    float64   `json:"wasted_usd_per_10k_turns"`
	TokenCountMethod   string    `json:"token_count_method"`
}

// UsageSnapshot captures provider-reported token usage from JSON or SSE payloads.
type UsageSnapshot struct {
	InputTokens         int  `json:"input_tokens"`
	CachedTokens        int  `json:"cached_tokens"`
	OutputTokens        int  `json:"output_tokens"`
	InputIncludesCached bool `json:"-"`
}

// AggregateStats summarizes session activity exposed on GET /_cacheguard/stats.
type AggregateStats struct {
	Requests              int     `json:"requests"`
	CacheBreaks           int     `json:"cache_breaks"`
	ToolsSortedCount      int     `json:"tools_sorted_count"`
	EstCachedTokens       int     `json:"est_cached_tokens"`
	EstMissedTokens       int     `json:"est_missed_tokens"`
	ReportedInputToks     int     `json:"reported_input_tokens"`
	ReportedCachedToks    int     `json:"reported_cached_tokens"`
	ReportedCacheableToks int     `json:"reported_cacheable_tokens"`
	EstWastedUSD10k       float64 `json:"est_wasted_usd_per_10k_turns"`
}

var (
	timestampRe = regexp.MustCompile(`\b20\d{2}-\d{2}-\d{2}[T\s]?\d{0,2}:?\d{0,2}`)
	uuidRe      = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
)

func EstimateTokens(text string) int {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return 0
	}
	return int(math.Max(1, math.Round(float64(len(trimmed))/3.7)))
}

type tokenizedPrefix struct {
	count  int
	pieces []string
	method string
	exact  bool
}

type cachedCodec struct {
	codec tokenizer.Codec
	mu    sync.Mutex
}

var codecCache sync.Map

func modelIsOrPrefixed(model, prefix string) bool {
	return model == prefix || strings.HasPrefix(model, prefix+"-")
}

func encodingForModel(model string) (tokenizer.Encoding, bool) {
	normalized := strings.ToLower(strings.TrimSpace(model))
	if slash := strings.LastIndex(normalized, "/"); slash >= 0 {
		normalized = normalized[slash+1:]
	}

	switch {
	case modelIsOrPrefixed(normalized, "gpt-5"), strings.HasPrefix(normalized, "gpt-5."), modelIsOrPrefixed(normalized, "gpt-4o"), modelIsOrPrefixed(normalized, "gpt-4.1"), modelIsOrPrefixed(normalized, "chatgpt-4o"), modelIsOrPrefixed(normalized, "o1"), modelIsOrPrefixed(normalized, "o3"), modelIsOrPrefixed(normalized, "o4"):
		return tokenizer.O200kBase, true
	case modelIsOrPrefixed(normalized, "gpt-4"), modelIsOrPrefixed(normalized, "gpt-3.5"), modelIsOrPrefixed(normalized, "gpt-35"), normalized == "text-embedding-ada-002":
		return tokenizer.Cl100kBase, true
	default:
		return "", false
	}
}

func getCachedCodec(model string) (tokenizer.Codec, *sync.Mutex, bool) {
	encoding, ok := encodingForModel(model)
	if !ok {
		return nil, nil, false
	}
	key := string(encoding)
	if entry, ok := codecCache.Load(key); ok {
		cached := entry.(*cachedCodec)
		return cached.codec, &cached.mu, true
	}
	codec, err := tokenizer.Get(encoding)
	if err != nil {
		return nil, nil, false
	}
	entry, _ := codecCache.LoadOrStore(key, &cachedCodec{codec: codec})
	cached := entry.(*cachedCodec)
	return cached.codec, &cached.mu, true
}

func tokenizePrefix(text, model string) tokenizedPrefix {
	codec, mu, ok := getCachedCodec(model)
	if !ok {
		return tokenizedPrefix{count: EstimateTokens(text), method: "estimate"}
	}
	mu.Lock()
	_, pieces, err := codec.Encode(text)
	mu.Unlock()
	if err != nil {
		return tokenizedPrefix{count: EstimateTokens(text), method: "estimate"}
	}
	return tokenizedPrefix{count: len(pieces), pieces: pieces, method: codec.GetName(), exact: true}
}

func commonTokenPrefixCount(prev, curr []string) int {
	limit := len(prev)
	if len(curr) < limit {
		limit = len(curr)
	}
	count := 0
	for count < limit && prev[count] == curr[count] {
		count++
	}
	return count
}

func byteOffsetAfterTokens(tokens []string, count int) int {
	if count > len(tokens) {
		count = len(tokens)
	}
	offset := 0
	for i := 0; i < count; i++ {
		offset += len(tokens[i])
	}
	return offset
}

func extractToolName(raw interface{}) string {
	obj, ok := raw.(map[string]interface{})
	if !ok {
		return ""
	}
	if fn, ok := obj["function"].(map[string]interface{}); ok {
		if name, ok := fn["name"].(string); ok {
			return name
		}
	}
	if name, ok := obj["name"].(string); ok {
		return name
	}
	return ""
}

var prefixTimestampNormalizeRe = regexp.MustCompile(`\b(20\d{2}-\d{2}-\d{2})([T ])(\d{2}):\d{2}(:\d{2}(?:\.\d+)?)?(Z|[+-]\d{2}:?\d{2})?\b`)

var dynamicTimeContextRe = regexp.MustCompile(`(?i)(current[_ -]?(?:time|date)|timestamp|server[_ -]time|system[_ -]time|\bnow\b|\btoday\b)`)

func normalizeTimestampLine(line string) (string, bool) {
	changed := false
	out := prefixTimestampNormalizeRe.ReplaceAllStringFunc(line, func(match string) string {
		parts := prefixTimestampNormalizeRe.FindStringSubmatch(match)
		if len(parts) < 6 {
			return match
		}
		seconds := ""
		if parts[4] != "" {
			seconds = ":00"
		}
		replacement := parts[1] + parts[2] + parts[3] + ":00" + seconds + parts[5]
		if replacement != match {
			changed = true
		}
		return replacement
	})
	return out, changed
}

func isBareTimestampLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimRight(trimmed, ".,;")
	trimmed = strings.TrimSpace(trimmed)
	trimmed = strings.Trim(trimmed, "<>[]()")
	trimmed = strings.TrimSpace(trimmed)
	return trimmed != "" && prefixTimestampNormalizeRe.FindString(trimmed) == trimmed
}

func normalizeTimestampText(text string) (string, bool) {
	changed := false
	lines := strings.SplitAfter(text, "\n")
	contextOnNextLine := false
	for i, line := range lines {
		hasContext := dynamicTimeContextRe.MatchString(line)
		carriedContext := contextOnNextLine
		shouldNormalize := hasContext || carriedContext
		if strings.TrimSpace(line) != "" && !hasContext {
			contextOnNextLine = false
		}
		if !shouldNormalize {
			continue
		}
		if carriedContext && !hasContext && !isBareTimestampLine(line) {
			continue
		}
		out, didChange := normalizeTimestampLine(line)
		if didChange {
			lines[i] = out
			changed = true
			contextOnNextLine = false
		} else if hasContext && !prefixTimestampNormalizeRe.MatchString(line) {
			contextOnNextLine = true
		}
	}
	if !changed {
		return text, false
	}
	return strings.Join(lines, ""), true
}

func normalizeTimestampContent(value interface{}) (interface{}, bool) {
	switch v := value.(type) {
	case string:
		return normalizeTimestampText(v)
	case []interface{}:
		changed := false
		for _, item := range v {
			obj, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			if text, ok := obj["text"].(string); ok {
				out, didChange := normalizeTimestampText(text)
				if didChange {
					obj["text"] = out
					changed = true
				}
			}
		}
		return value, changed
	default:
		return value, false
	}
}

func setNormalizedTimestampContent(root map[string]interface{}, key string) bool {
	value, ok := root[key]
	if !ok {
		return false
	}
	out, changed := normalizeTimestampContent(value)
	if changed {
		root[key] = out
	}
	return changed
}

func decodeJSONBodyPreserveNumbers(rawBody []byte) (map[string]interface{}, bool) {
	var root map[string]interface{}
	decoder := json.NewDecoder(strings.NewReader(string(rawBody)))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return nil, false
	}
	var extra interface{}
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, false
	}
	return root, true
}

// NormalizePrefixTimestamps rounds volatile date-time strings in stable system/developer
// prompt prefixes to the hour. Unlike moving timestamps into the latest user turn, this
// transformation is idempotent across requests even though the client never sees the
// proxy-mutated copy of prior conversation history.
func NormalizePrefixTimestamps(rawBody []byte) ([]byte, bool) {
	root, ok := decodeJSONBodyPreserveNumbers(rawBody)
	if !ok {
		return rawBody, false
	}

	changed := false
	changed = setNormalizedTimestampContent(root, "system") || changed
	changed = setNormalizedTimestampContent(root, "instructions") || changed

	if messages, ok := root["messages"].([]interface{}); ok {
		for _, rawMessage := range messages {
			message, ok := rawMessage.(map[string]interface{})
			if !ok {
				break
			}
			role, _ := message["role"].(string)
			if role != "system" && role != "developer" {
				break
			}
			if content, ok := message["content"]; ok {
				out, didChange := normalizeTimestampContent(content)
				if didChange {
					message["content"] = out
					changed = true
				}
			}
		}
	}

	if !changed {
		return rawBody, false
	}
	out, err := json.Marshal(root)
	if err != nil {
		return rawBody, false
	}
	return out, true
}

// CanonicalizeTools deterministically sorts `tools[]` by tool name and normalizes
// JSON key ordering (Go encoding/json sorts map keys lexicographically) so unstable
// MCP/SDK tool ordering never invalidates LLM KV prompt caches.
func CanonicalizeTools(rawBody []byte) ([]byte, bool, int) {
	root, ok := decodeJSONBodyPreserveNumbers(rawBody)
	if !ok {
		return rawBody, false, 0
	}

	rawTools, ok := root["tools"].([]interface{})
	if !ok || len(rawTools) <= 1 {
		return rawBody, false, len(rawTools)
	}

	origOrder := make([]string, len(rawTools))
	sortedTools := make([]interface{}, len(rawTools))
	for i, t := range rawTools {
		origOrder[i] = extractToolName(t)
		sortedTools[i] = t
	}

	sort.SliceStable(sortedTools, func(i, j int) bool {
		return extractToolName(sortedTools[i]) < extractToolName(sortedTools[j])
	})

	changed := false
	for i := range sortedTools {
		if extractToolName(sortedTools[i]) != origOrder[i] {
			changed = true
			break
		}
	}
	if !changed {
		return rawBody, false, len(rawTools)
	}

	root["tools"] = sortedTools
	out, err := json.Marshal(root)
	if err != nil {
		return rawBody, false, len(rawTools)
	}
	return out, true, len(rawTools)
}

func hashCanonicalPayload(payload string) string {
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

func canonicalDataURL(raw string) string {
	if len(raw) < 256 || !strings.HasPrefix(raw, "data:") {
		return raw
	}
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return raw
	}
	metadata := raw[:comma]
	if !strings.Contains(strings.ToLower(metadata), ";base64") {
		return raw
	}
	return metadata + ",sha256:" + hashCanonicalPayload(raw[comma+1:])
}

// canonicalizeInlineBinaryData replaces large inline media payloads with stable
// hashes before token analysis. Multimodal binary content is not provider-text
// BPE, and flat image data can otherwise make the tokenizer quadratic.
func canonicalizeInlineBinaryData(value interface{}) {
	switch node := value.(type) {
	case map[string]interface{}:
		if rawURL, ok := node["url"].(string); ok {
			node["url"] = canonicalDataURL(rawURL)
		}
		if rawImageURL, ok := node["image_url"].(string); ok {
			node["image_url"] = canonicalDataURL(rawImageURL)
		}
		if source, ok := node["source"].(map[string]interface{}); ok {
			if sourceType, _ := source["type"].(string); sourceType == "base64" {
				if data, ok := source["data"].(string); ok && len(data) >= 256 {
					source["data"] = "sha256:" + hashCanonicalPayload(data)
				}
			}
		}
		for _, child := range node {
			canonicalizeInlineBinaryData(child)
		}
	case []interface{}:
		for _, child := range node {
			canonicalizeInlineBinaryData(child)
		}
	}
}

func buildCanonicalPrefix(root map[string]interface{}) (prefix string, model string, provider string, toolCount int) {
	canonicalizeInlineBinaryData(root)
	if m, ok := root["model"].(string); ok {
		model = m
	}

	provider = "openai"
	if _, hasSystem := root["system"]; hasSystem {
		provider = "anthropic"
	} else if _, hasInst := root["instructions"]; hasInst {
		provider = "openai-responses"
	}

	var b strings.Builder
	writeRecordSeparator := func() {
		if b.Len() > 0 {
			b.WriteString("\x00\n")
		}
	}
	writeSection := func(label string, value interface{}) {
		raw, _ := json.Marshal(value)
		writeRecordSeparator()
		b.WriteString(label)
		b.WriteString(":\n")
		b.Write(raw)
	}

	// System / Instructions always sit at token 0. Separators are written before
	// records rather than after them, with NUL as a BPE barrier before the newline,
	// so appending a later record never retokenizes synthetic framing from the
	// previous turn. JSON-marshaled content escapes NUL, so raw NUL cannot appear
	// inside a record itself.
	if sys, ok := root["system"]; ok {
		writeSection("SYSTEM", sys)
	}
	if inst, ok := root["instructions"]; ok {
		writeSection("INSTRUCTIONS", inst)
	}

	// Tools come next in provider prompt compilation
	if tools, ok := root["tools"].([]interface{}); ok {
		toolCount = len(tools)
		writeSection("TOOLS", tools)
	}

	// Messages or Responses input array
	if msgs, ok := root["messages"].([]interface{}); ok {
		writeRecordSeparator()
		b.WriteString("MESSAGES:\n")
		for i, m := range msgs {
			if i > 0 {
				b.WriteString("\x00\n")
			}
			mb, _ := json.Marshal(m)
			b.Write(mb)
		}
	} else if inp, ok := root["input"].([]interface{}); ok {
		writeRecordSeparator()
		b.WriteString("INPUT:\n")
		for i, item := range inp {
			if i > 0 {
				b.WriteString("\x00\n")
			}
			ib, _ := json.Marshal(item)
			b.Write(ib)
		}
	} else if inpStr, ok := root["input"].(string); ok {
		writeRecordSeparator()
		b.WriteString("INPUT:\n")
		b.WriteString(inpStr)
	}

	return b.String(), model, provider, toolCount
}

func deriveSessionKey(explicit string, model string, root map[string]interface{}) string {
	if strings.TrimSpace(explicit) != "" {
		return explicit
	}
	// Group turns by model + first ~120 chars of static system instruction when no header is provided.
	seed := model
	if sys, ok := root["system"]; ok {
		raw, _ := json.Marshal(sys)
		if len(raw) > 120 {
			raw = raw[:120]
		}
		seed += ":" + string(raw)
	} else if msgs, ok := root["messages"].([]interface{}); ok && len(msgs) > 0 {
		raw, _ := json.Marshal(msgs[0])
		if len(raw) > 120 {
			raw = raw[:120]
		}
		seed += ":" + string(raw)
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:6])
}

type sessionState struct {
	turns          int
	lastPrefix     string
	lastTools      []string
	lastTokenCount int
	lastPieces     []string
	lastMethod     string
	lastExact      bool
}

// SessionTracker maintains per-session previous-turn prefixes and aggregate cache telemetry.
type SessionTracker struct {
	mu       sync.Mutex
	sessions map[string]*sessionState
	stats    AggregateStats
	recent   []TurnAnalysis
}

func NewSessionTracker() *SessionTracker {
	return &SessionTracker{
		sessions: make(map[string]*sessionState),
		recent:   make([]TurnAnalysis, 0, 64),
	}
}

func toolNameList(root map[string]interface{}) []string {
	tools, ok := root["tools"].([]interface{})
	if !ok {
		return nil
	}
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = extractToolName(t)
	}
	return names
}

func sameStringSetDifferentOrder(a, b []string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	diffOrder := false
	for i := range a {
		if a[i] != b[i] {
			diffOrder = true
			break
		}
	}
	if !diffOrder {
		return false
	}
	ca := append([]string(nil), a...)
	cb := append([]string(nil), b...)
	sort.Strings(ca)
	sort.Strings(cb)
	for i := range ca {
		if ca[i] != cb[i] {
			return false
		}
	}
	return true
}

func diagnoseCause(prev, curr, prefixTail, divPrev, divCurr string, prevTools, currTools []string, tokenBoundaryBreak bool) string {
	if prev == "" {
		return "Cold cache write (first turn in session)"
	}
	if tokenBoundaryBreak {
		return "BPE boundary merge invalidated trailing prefix token(s)"
	}
	if len(curr) >= len(prev) && strings.HasPrefix(curr, prev) {
		return "Clean append (100% KV prefix reuse)"
	}
	if sameStringSetDifferentOrder(prevTools, currTools) {
		return "Tool array order shuffled between turns (run with --fix-tools to auto-sort)"
	}
	win := prefixTail + divPrev
	if len(divCurr) > 0 {
		win += "\n" + prefixTail + divCurr
	}
	if timestampRe.MatchString(win) {
		return "Dynamic timestamp mutated inside prompt prefix"
	}
	if uuidRe.MatchString(win) {
		return "Session/request UUID mutated inside static prefix"
	}
	return "Mid-prefix edit or whitespace divergence invalidated downstream KV cache"
}

func (t *SessionTracker) appendRecentLocked(analysis TurnAnalysis) {
	const maxRecent = 64
	t.recent = append(t.recent, analysis)
	if len(t.recent) > maxRecent {
		copy(t.recent, t.recent[len(t.recent)-maxRecent:])
		t.recent = t.recent[:maxRecent]
	}
}

// RecentAnalyses returns the newest tracked turn analyses first.
func (t *SessionTracker) RecentAnalyses(limit int) []TurnAnalysis {
	t.mu.Lock()
	defer t.mu.Unlock()
	if limit <= 0 || limit > len(t.recent) {
		limit = len(t.recent)
	}
	out := make([]TurnAnalysis, 0, limit)
	for i := len(t.recent) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, t.recent[i])
	}
	return out
}

// AnalyzeRequest compares an outgoing LLM JSON body against the session's previous turn.
func (t *SessionTracker) AnalyzeRequest(explicitSession string, body []byte, toolsSorted bool) TurnAnalysis {
	var root map[string]interface{}
	if err := json.Unmarshal(body, &root); err != nil {
		return TurnAnalysis{
			SessionID: "raw",
			Cause:     "Non-JSON request body passed through",
		}
	}

	prefix, model, provider, toolCount := buildCanonicalPrefix(root)
	currTools := toolNameList(root)
	sessID := deriveSessionKey(explicitSession, model, root)
	currTokens := tokenizePrefix(prefix, model)
	currTok := currTokens.count

	t.mu.Lock()
	defer t.mu.Unlock()

	t.stats.Requests++
	if toolsSorted {
		t.stats.ToolsSortedCount++
	}

	st, exists := t.sessions[sessID]
	if !exists {
		st = &sessionState{}
		t.sessions[sessID] = st
	}
	st.turns++

	prev := st.lastPrefix
	prevTok := st.lastTokenCount
	if prevTok == 0 && prev != "" {
		prevTok = EstimateTokens(prev)
	}

	if st.turns == 1 {
		st.lastPrefix = prefix
		st.lastTools = currTools
		st.lastTokenCount = currTokens.count
		st.lastPieces = currTokens.pieces
		st.lastMethod = currTokens.method
		st.lastExact = currTokens.exact
		analysis := TurnAnalysis{
			AnalyzedAt:         time.Now(),
			SessionID:          sessID,
			Turn:               1,
			Model:              model,
			Provider:           provider,
			CurrTokensEst:      currTok,
			HitRatePct:         0,
			Cause:              "Cold cache write (Turn 1 baseline)",
			ToolsCanonicalized: toolsSorted,
			ToolCount:          toolCount,
			TokenCountMethod:   currTokens.method,
		}
		t.appendRecentLocked(analysis)
		return analysis
	}

	lcp := 0
	cachedTok := 0
	tokenSpaceComparable := st.lastExact == currTokens.exact && (!st.lastExact || st.lastMethod == currTokens.method)
	if st.lastExact && currTokens.exact && st.lastMethod == currTokens.method {
		tokenLCP := commonTokenPrefixCount(st.lastPieces, currTokens.pieces)
		cachedTok = tokenLCP
		lcp = byteOffsetAfterTokens(st.lastPieces, tokenLCP)
	} else if tokenSpaceComparable {
		minLen := len(prev)
		if len(prefix) < minLen {
			minLen = len(prefix)
		}
		for lcp < minLen && prev[lcp] == prefix[lcp] {
			lcp++
		}
		cachedTok = EstimateTokens(prev[:lcp])
	}

	cachedPrefix := prev[:lcp]
	missedTok := prevTok - cachedTok
	if missedTok < 0 {
		missedTok = 0
	}

	hitRate := 100.0
	if prevTok > 0 {
		hitRate = math.Round((float64(cachedTok)/float64(prevTok))*1000) / 10
	}

	breakLine := 0
	if cachedTok < prevTok {
		breakLine = strings.Count(cachedPrefix, "\n") + 1
	}

	tailStart := lcp - 48
	if tailStart < 0 {
		tailStart = 0
	}
	prevEnd := lcp + 160
	if prevEnd > len(prev) {
		prevEnd = len(prev)
	}
	currEnd := lcp + 160
	if currEnd > len(prefix) {
		currEnd = len(prefix)
	}

	tokenBoundaryBreak := st.lastExact && currTokens.exact && st.lastMethod == currTokens.method &&
		len(prefix) >= len(prev) && strings.HasPrefix(prefix, prev) && cachedTok < prevTok
	cause := diagnoseCause(prev, prefix, prev[tailStart:lcp], prev[lcp:prevEnd], prefix[lcp:currEnd], st.lastTools, currTools, tokenBoundaryBreak)
	if !tokenSpaceComparable {
		cause = "Tokenizer encoding changed between turns (cache prefix not comparable)"
	}

	// Assume ~$2.70 / 1M missed tokens penalty across 10k turns (Sonnet 4.6: $3.00 vs $0.30 cache read)
	wastedUSD := math.Round((float64(missedTok)*10000.0/1_000_000.0)*2.70*100) / 100

	t.stats.EstCachedTokens += cachedTok
	t.stats.EstMissedTokens += missedTok
	if missedTok > 0 && breakLine > 0 {
		t.stats.CacheBreaks++
		t.stats.EstWastedUSD10k = math.Round((t.stats.EstWastedUSD10k+wastedUSD)*100) / 100
	}

	st.lastPrefix = prefix
	st.lastTools = currTools
	st.lastTokenCount = currTokens.count
	st.lastPieces = currTokens.pieces
	st.lastMethod = currTokens.method
	st.lastExact = currTokens.exact

	analysis := TurnAnalysis{
		AnalyzedAt:         time.Now(),
		SessionID:          sessID,
		Turn:               st.turns,
		Model:              model,
		Provider:           provider,
		PrevTokensEst:      prevTok,
		CurrTokensEst:      currTok,
		CachedTokensEst:    cachedTok,
		MissedTokensEst:    missedTok,
		HitRatePct:         hitRate,
		BreakLine:          breakLine,
		Cause:              cause,
		ToolsCanonicalized: toolsSorted,
		ToolCount:          toolCount,
		WastedUSDPer10k:    wastedUSD,
		TokenCountMethod:   currTokens.method,
	}
	t.appendRecentLocked(analysis)
	return analysis
}

// ParseUsageFromBody extracts reported input/cached/output token counts from JSON or SSE response bodies.
func ParseUsageFromBody(body []byte) (UsageSnapshot, bool) {
	lines := strings.Split(string(body), "\n")
	var best UsageSnapshot
	found := false

	scanObj := func(raw []byte) {
		var obj map[string]interface{}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return
		}
		var u map[string]interface{}
		if topU, ok := obj["usage"].(map[string]interface{}); ok {
			u = topU
		} else if msg, ok := obj["message"].(map[string]interface{}); ok {
			if msgU, ok := msg["usage"].(map[string]interface{}); ok {
				u = msgU
			}
		} else if resp, ok := obj["response"].(map[string]interface{}); ok {
			if respU, ok := resp["usage"].(map[string]interface{}); ok {
				u = respU
			}
		}
		if u == nil {
			return
		}
		if v, ok := u["prompt_tokens"].(float64); ok {
			best.InputTokens = int(v)
			best.InputIncludesCached = true
			found = true
		}
		if v, ok := u["input_tokens"].(float64); ok {
			best.InputTokens = int(v)
			best.InputIncludesCached = true
			found = true
		}
		if v, ok := u["cache_read_input_tokens"].(float64); ok {
			best.CachedTokens = int(v)
			best.InputIncludesCached = false
			found = true
		}
		if details, ok := u["prompt_tokens_details"].(map[string]interface{}); ok {
			if v, ok := details["cached_tokens"].(float64); ok {
				best.CachedTokens = int(v)
				found = true
			}
		}
		if details, ok := u["input_tokens_details"].(map[string]interface{}); ok {
			if v, ok := details["cached_tokens"].(float64); ok {
				best.CachedTokens = int(v)
				found = true
			}
		}
		if v, ok := u["completion_tokens"].(float64); ok {
			best.OutputTokens = int(v)
		}
		if v, ok := u["output_tokens"].(float64); ok {
			best.OutputTokens = int(v)
		}
	}

	scanObj(body)
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(trim, "data:"))
			if payload != "" && payload != "[DONE]" {
				scanObj([]byte(payload))
			}
		}
	}

	return best, found
}

func (t *SessionTracker) RecordUsage(u UsageSnapshot) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stats.ReportedInputToks += u.InputTokens
	t.stats.ReportedCachedToks += u.CachedTokens
	cacheable := u.InputTokens
	if !u.InputIncludesCached {
		cacheable += u.CachedTokens
	}
	t.stats.ReportedCacheableToks += cacheable
}

func (t *SessionTracker) Stats() AggregateStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stats
}

func FormatTerminalSummary(a TurnAnalysis) string {
	status := "COLD"
	if a.Turn > 1 && a.BreakLine == 0 {
		status = fmt.Sprintf("HIT %.1f%%", a.HitRatePct)
	} else if a.Turn > 1 && a.BreakLine > 0 {
		status = fmt.Sprintf("BREAK %.1f%% @L%d", a.HitRatePct, a.BreakLine)
	}
	fixTag := ""
	if a.ToolsCanonicalized {
		fixTag = " [tools-sorted]"
	}
	approxPrefix := "~"
	if a.TokenCountMethod != "" && a.TokenCountMethod != "estimate" {
		approxPrefix = ""
	}
	return fmt.Sprintf("[cache-guard] sess=%s turn=%d %s%s cached=%s%dtok missed=%s%dtok | %s",
		a.SessionID, a.Turn, status, fixTag, approxPrefix, a.CachedTokensEst, approxPrefix, a.MissedTokensEst, a.Cause)
}
