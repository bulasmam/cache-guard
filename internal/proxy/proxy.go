package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/bulasmam/cache-guard/internal/analyzer"
)

type Config struct {
	FixTools      bool
	FixTimestamps bool
	UpstreamURL   string
	OpenAIURL     string
	AnthropicURL  string
	OpenRouterURL string
	LogWriter     io.Writer
	Tracker       *analyzer.SessionTracker
}

const (
	ansiReset = "\033[0m"
	ansiGreen = "\033[38;2;154;248;172m"
	ansiDim   = "\033[38;2;88;130;100m"
	ansiWarn  = "\033[38;2;255;214;102m"
	ansiRed   = "\033[38;2;255;107;107m"
)

// NewHandler creates the streaming-safe reverse proxy + stats HTTP handler.
func NewHandler(cfg Config) http.Handler {
	if cfg.Tracker == nil {
		cfg.Tracker = analyzer.NewSessionTracker()
	}
	if cfg.OpenAIURL == "" {
		cfg.OpenAIURL = "https://api.openai.com"
	}
	if cfg.AnthropicURL == "" {
		cfg.AnthropicURL = "https://api.anthropic.com"
	}
	if cfg.OpenRouterURL == "" {
		cfg.OpenRouterURL = "https://openrouter.ai"
	}

	mux := http.NewServeMux()

	mux.HandleFunc("/_cacheguard/stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cfg.Tracker.Stats())
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		targetBase := cfg.UpstreamURL
		if targetBase == "" {
			switch {
			case strings.HasPrefix(r.URL.Path, "/v1/messages"):
				targetBase = cfg.AnthropicURL
			case strings.HasPrefix(r.URL.Path, "/api/v1/"):
				targetBase = cfg.OpenRouterURL
			default:
				targetBase = cfg.OpenAIURL
			}
		}

		targetURL, err := url.Parse(targetBase)
		if err != nil {
			http.Error(w, "invalid upstream URL", http.StatusBadGateway)
			return
		}

		var analysis analyzer.TurnAnalysis
		var didAnalyze bool
		timestampsNormalized := false

		if r.Method == http.MethodPost && r.Body != nil {
			rawBody, readErr := io.ReadAll(r.Body)
			_ = r.Body.Close()
			if readErr == nil {
				outBody := rawBody
				toolsSorted := false
				if cfg.FixTools {
					sortedBody, changed, _ := analyzer.CanonicalizeTools(rawBody)
					if changed {
						outBody = sortedBody
						toolsSorted = true
					}
				}
				if cfg.FixTimestamps {
					normalizedBody, changed := analyzer.NormalizePrefixTimestamps(outBody)
					if changed {
						outBody = normalizedBody
						timestampsNormalized = true
					}
				}

				sessHeader := r.Header.Get("X-Cache-Guard-Session")
				analysis = cfg.Tracker.AnalyzeRequest(sessHeader, outBody, toolsSorted)
				didAnalyze = true

				if cfg.LogWriter != nil {
					logTurn(cfg.LogWriter, analysis)
				}

				r.Body = io.NopCloser(bytes.NewReader(outBody))
				r.ContentLength = int64(len(outBody))
				r.Header.Del("Content-Length")
			}
		}

		rp := httputil.NewSingleHostReverseProxy(targetURL)
		rp.FlushInterval = -1 // Preserve token-by-token SSE streaming latency

		origDirector := rp.Director
		rp.Director = func(req *http.Request) {
			origDirector(req)
			req.Host = targetURL.Host
			// Ask upstream for uncompressed responses if sniffing usage cleanly, or pass Accept-Encoding through
			req.Header.Del("Accept-Encoding")
		}

		rp.ModifyResponse = func(resp *http.Response) error {
			if didAnalyze {
				resp.Header.Set("X-Cache-Guard-Turn", fmt.Sprintf("%d", analysis.Turn))
				resp.Header.Set("X-Cache-Guard-Hit-Est", fmt.Sprintf("%.1f", analysis.HitRatePct))
				if analysis.ToolsCanonicalized {
					resp.Header.Set("X-Cache-Guard-Tools-Sorted", "true")
				}
				if timestampsNormalized {
					resp.Header.Set("X-Cache-Guard-Timestamps-Normalized", "true")
				}
			}

			// Tee response body so SSE chunks stream immediately while recording usage telemetry
			var sniffBuf bytes.Buffer
			origBody := resp.Body
			resp.Body = &usageSniffReadCloser{
				inner: origBody,
				buf:   &sniffBuf,
				onClose: func() {
					if u, ok := analyzer.ParseUsageFromBody(sniffBuf.Bytes()); ok {
						cfg.Tracker.RecordUsage(u)
					}
				},
			}
			return nil
		}

		rp.ServeHTTP(w, r)
	})

	return mux
}

func logTurn(w io.Writer, a analyzer.TurnAnalysis) {
	color := ansiGreen
	if a.Turn == 1 {
		color = ansiDim
	} else if a.BreakLine > 0 {
		color = ansiRed
	}
	if a.ToolsCanonicalized {
		color = ansiWarn
	}
	_, _ = fmt.Fprintf(w, "%s%s%s\n", color, analyzer.FormatTerminalSummary(a), ansiReset)
}

type usageSniffReadCloser struct {
	inner   io.ReadCloser
	buf     *bytes.Buffer
	onClose func()
}

func (u *usageSniffReadCloser) Read(p []byte) (int, error) {
	n, err := u.inner.Read(p)
	if n > 0 && u.buf.Len() < 512*1024 {
		u.buf.Write(p[:n])
	}
	return n, err
}

func (u *usageSniffReadCloser) Close() error {
	err := u.inner.Close()
	if u.onClose != nil {
		u.onClose()
	}
	return err
}
