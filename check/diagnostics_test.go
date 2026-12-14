package check

import (
	"context"
	"log/slog"
	"testing"

	proxyutils "github.com/sinspired/subs-check-pro/v3/proxy"
)

type diagnosticLevelCaptureHandler struct {
	records []slog.Record
}

func (h *diagnosticLevelCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *diagnosticLevelCaptureHandler) Handle(_ context.Context, record slog.Record) error {
	h.records = append(h.records, record)
	return nil
}

func (h *diagnosticLevelCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *diagnosticLevelCaptureHandler) WithGroup(string) slog.Handler { return h }

func captureDiagnosticRecords(t *testing.T, run func()) []slog.Record {
	t.Helper()
	handler := &diagnosticLevelCaptureHandler{}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })
	run()
	return handler.records
}

func TestIPLocationDiagnosticUsesDebugLevel(t *testing.T) {
	result := Result{
		Proxy:          map[string]any{"name": "node"},
		CountryCodeTag: "US²",
		Openai:         true,
		OpenaiRegion:   "US",
		Claude:         true,
		ClaudeRegion:   "GB",
		IPDiagnostics: proxyutils.ProxyCountryDiagnostics{
			IP:          "198.51.100.10",
			IPAPISource: "example-ip-api",
		},
	}

	records := captureDiagnosticRecords(t, func() {
		logIPLocationDiscrepancy(&result, "US²")
	})
	if len(records) != 1 {
		t.Fatalf("expected one location diagnostic, got %d", len(records))
	}
	if records[0].Level != slog.LevelDebug {
		t.Fatalf("location diagnostic level = %v, want DEBUG", records[0].Level)
	}
}

func TestTraceIPConflictDiagnosticUsesDebugLevel(t *testing.T) {
	records := captureDiagnosticRecords(t, func() {
		logTraceIPConflictSkipped(&Result{
			Proxy:         map[string]any{"name": "node"},
			OpenaiTraceIP: "198.51.100.10",
			ClaudeTraceIP: "198.51.100.11",
		})
	})
	if len(records) != 1 || records[0].Level != slog.LevelDebug {
		t.Fatalf("Trace IP conflict diagnostic should be DEBUG, got %+v", records)
	}
}

func TestAPISourceRoutineSummaryUsesDebugLevel(t *testing.T) {
	provider := newAPIProviderAudit()
	provider.attempts = 1
	provider.selected = 1
	provider.uniqueIPs["198.51.100.10"] = struct{}{}
	provider.addEvidence("198.51.100.10", false, "")

	records := captureDiagnosticRecords(t, func() {
		logAPIProviderSummary("IPAPI", map[string]*apiProviderAudit{"healthy.example": provider}, false)
	})
	if len(records) != 1 || records[0].Level != slog.LevelDebug {
		t.Fatalf("routine API source summary should be DEBUG, got %+v", records)
	}
}
