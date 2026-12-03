package analyzer

import (
	"strings"
	"testing"
	"time"
)

func TestRecentAnalysesNewestFirst(t *testing.T) {
	tr := NewSessionTracker()
	turn1 := []byte(`{"model":"gpt-4.1","messages":[{"role":"user","content":"hi"}]}`)
	turn2 := []byte(`{"model":"gpt-4.1","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]}`)
	tr.AnalyzeRequest("recent-test", turn1, false)
	tr.AnalyzeRequest("recent-test", turn2, false)

	recent := tr.RecentAnalyses(2)
	if len(recent) != 2 {
		t.Fatalf("expected 2 recent analyses, got %d", len(recent))
	}
	if recent[0].Turn != 2 || recent[1].Turn != 1 {
		t.Fatalf("expected newest-first turns [2 1], got [%d %d]", recent[0].Turn, recent[1].Turn)
	}
	if recent[0].AnalyzedAt.IsZero() {
		t.Fatalf("expected AnalyzedAt to be populated")
	}
}

func TestRenderDashboardIncludesStatsAndRecentBreak(t *testing.T) {
	now := time.Date(2026, 12, 3, 15, 45, 0, 0, time.UTC)
	stats := AggregateStats{
		Requests:           3,
		CacheBreaks:        1,
		ToolsSortedCount:   2,
		EstCachedTokens:    1200,
		EstMissedTokens:    300,
		ReportedInputToks:  2000,
		ReportedCachedToks: 1500,
		EstWastedUSD10k:    0.81,
	}
	analysis := TurnAnalysis{
		AnalyzedAt:      now,
		SessionID:       "demo-session",
		Turn:            3,
		HitRatePct:      6.3,
		BreakLine:       2,
		CachedTokensEst: 120,
		MissedTokensEst: 300,
		Cause:           "Tool array order shuffled between turns",
	}

	frame := RenderDashboard(stats, []TurnAnalysis{analysis}, DashboardOptions{
		Address:   "127.0.0.1:8787",
		FixTools:  true,
		StartedAt: now.Add(-90 * time.Second),
		Now:       now,
		Width:     100,
	})

	for _, want := range []string{
		"CACHE-GUARD LIVE KV CACHE MONITOR",
		"uptime 00:01:30",
		"cache_breaks=1",
		"BREAK 6.3% @L2",
		"Tool array order shuffled",
		"ctrl+c to stop",
	} {
		if !strings.Contains(frame, want) {
			t.Fatalf("expected dashboard frame to contain %q\nframe:\n%s", want, frame)
		}
	}
}

func TestRenderDashboardStripsTerminalControls(t *testing.T) {
	now := time.Date(2026, 12, 3, 15, 45, 0, 0, time.UTC)
	analysis := TurnAnalysis{
		AnalyzedAt: now,
		SessionID:  "evil\x1b[2J\x1b[H-session",
		Turn:       2,
	}
	frame := RenderDashboard(AggregateStats{}, []TurnAnalysis{analysis}, DashboardOptions{Now: now})
	if strings.Contains(frame, "evil\x1b[2J") || strings.Contains(frame, "\x1b[2J\x1b[H-session") {
		t.Fatalf("dashboard replayed terminal controls from session id:\n%q", frame)
	}
	if !strings.Contains(frame, "evil[2J[H-s") {
		t.Fatalf("expected sanitized session id in frame:\n%s", frame)
	}
}
