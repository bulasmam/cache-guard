package analyzer

import (
	"fmt"
	"strings"
	"time"
	"unicode"
)

const (
	dashboardGreen = "\033[38;2;154;248;172m"
	dashboardDim   = "\033[38;2;88;130;100m"
	dashboardRed   = "\033[38;2;255;107;107m"
	dashboardReset = "\033[0m"
)

// DashboardOptions configures the zero-dependency terminal dashboard renderer.
type DashboardOptions struct {
	Address   string
	FixTools  bool
	StartedAt time.Time
	Now       time.Time
	Width     int
}

func dashboardClip(text string, width int) string {
	var clean strings.Builder
	clean.Grow(len(text))
	for _, r := range text {
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			clean.WriteByte(' ')
		case unicode.IsControl(r):
			// Strip control bytes (including ESC) so client-controlled session IDs
			// cannot inject terminal control sequences into the dashboard.
		default:
			clean.WriteRune(r)
		}
	}
	text = clean.String()
	runes := []rune(text)
	if width <= 0 {
		return ""
	}
	if len(runes) <= width {
		return text
	}
	if width == 1 {
		return "…"
	}
	return string(runes[:width-1]) + "…"
}

func dashboardPad(text string, width int) string {
	clipped := dashboardClip(text, width)
	padding := width - len([]rune(clipped))
	if padding <= 0 {
		return clipped
	}
	return clipped + strings.Repeat(" ", padding)
}

func dashboardStatus(a TurnAnalysis) string {
	if a.Turn == 1 {
		return "COLD"
	}
	if a.BreakLine > 0 {
		return fmt.Sprintf("BREAK %.1f%% @L%d", a.HitRatePct, a.BreakLine)
	}
	return fmt.Sprintf("HIT %.1f%%", a.HitRatePct)
}

func dashboardUptime(start, now time.Time) string {
	if start.IsZero() {
		return "00:00:00"
	}
	if now.IsZero() {
		now = time.Now()
	}
	if now.Before(start) {
		return "00:00:00"
	}
	d := now.Sub(start).Round(time.Second)
	hours := int(d.Hours())
	minutes := int(d.Minutes()) % 60
	seconds := int(d.Seconds()) % 60
	return fmt.Sprintf("%02d:%02d:%02d", hours, minutes, seconds)
}

// RenderDashboard renders one full TUI frame as a string so it is deterministic to test.
func RenderDashboard(stats AggregateStats, recent []TurnAnalysis, opts DashboardOptions) string {
	width := opts.Width
	if width <= 0 {
		width = 80
	}
	if width < 80 {
		width = 80
	}
	if width > 132 {
		width = 132
	}
	inner := width - 2

	var b strings.Builder
	border := "+" + strings.Repeat("-", inner) + "+"
	writeLine := func(content string) {
		b.WriteString(dashboardDim + "|" + dashboardPad(content, inner) + "|" + dashboardReset + "\n")
	}
	writeColoredLine := func(content, color string) {
		b.WriteString(color + "|" + dashboardPad(content, inner) + "|" + dashboardReset + "\n")
	}

	b.WriteString(dashboardGreen + border + dashboardReset + "\n")
	writeLine(fmt.Sprintf(" CACHE-GUARD LIVE KV CACHE MONITOR  %s  uptime %s", opts.Address, dashboardUptime(opts.StartedAt, opts.Now)))
	writeLine(fmt.Sprintf(" fix-tools=%t  live stats: /_cacheguard/stats", opts.FixTools))
	writeLine("")

	providerHit := 0.0
	providerInputTotal := stats.ReportedCacheableToks
	if providerInputTotal == 0 {
		providerInputTotal = stats.ReportedInputToks
	}
	if providerInputTotal > 0 {
		providerHit = float64(stats.ReportedCachedToks) * 100 / float64(providerInputTotal)
	}
	writeLine(fmt.Sprintf(" requests=%d  cache_breaks=%d  tools_sorted=%d", stats.Requests, stats.CacheBreaks, stats.ToolsSortedCount))
	writeLine(fmt.Sprintf(" est_cached_tokens=%d  est_missed_tokens=%d  est_waste_usd_per_10k=$%.2f", stats.EstCachedTokens, stats.EstMissedTokens, stats.EstWastedUSD10k))
	writeLine(fmt.Sprintf(" provider_input_tokens=%d  provider_cached_tokens=%d  provider_hit=%.1f%%", stats.ReportedInputToks, stats.ReportedCachedToks, providerHit))
	writeLine("")
	writeLine(" RECENT TURNS")

	fixedColumns := 63
	causeWidth := inner - fixedColumns
	if causeWidth < 8 {
		causeWidth = 8
	}
	writeLine(" " + dashboardPad("TIME", 8) + " " + dashboardPad("SESSION", 12) + " " + dashboardPad("TURN", 4) + " " + dashboardPad("STATUS", 16) + " " + dashboardPad("CACHED", 8) + " " + dashboardPad("MISSED", 8) + " " + dashboardPad("CAUSE", causeWidth))

	if len(recent) == 0 {
		writeLine(" waiting for first LLM request...")
	} else {
		maxRows := 8
		if len(recent) < maxRows {
			maxRows = len(recent)
		}
		for i := 0; i < maxRows; i++ {
			a := recent[i]
			at := "--:--:--"
			if !a.AnalyzedAt.IsZero() {
				at = a.AnalyzedAt.Local().Format("15:04:05")
			}
			countPrefix := "~"
			if a.TokenCountMethod != "" && a.TokenCountMethod != "estimate" {
				countPrefix = ""
			}
			row := " " + dashboardPad(at, 8) +
				" " + dashboardPad(a.SessionID, 12) +
				" " + dashboardPad(fmt.Sprintf("%d", a.Turn), 4) +
				" " + dashboardPad(dashboardStatus(a), 16) +
				" " + dashboardPad(fmt.Sprintf("%s%d", countPrefix, a.CachedTokensEst), 8) +
				" " + dashboardPad(fmt.Sprintf("%s%d", countPrefix, a.MissedTokensEst), 8) +
				" " + dashboardPad(a.Cause, causeWidth)
			if a.BreakLine > 0 {
				writeColoredLine(row, dashboardRed)
			} else {
				writeLine(row)
			}
		}
	}

	writeLine("")
	writeLine(" ctrl+c to stop")
	b.WriteString(dashboardGreen + border + dashboardReset + "\n")
	return b.String()
}
