package check

import (
	"fmt"
	"testing"

	proxyutils "github.com/sinspired/subs-check-pro/v3/proxy"
)

func TestAPIAuditFlagsRepeatedSameFamilyIPAPIMismatch(t *testing.T) {
	audit := newAPISourceAudit()
	for i, ip := range []string{"198.51.100.10", "198.51.100.11", "198.51.100.12"} {
		traceIP := fmt.Sprintf("203.0.113.%d", i+1)
		audit.Record(Result{
			IPDiagnostics: proxyutils.ProxyCountryDiagnostics{
				IP:            ip,
				IPAPISource:   "wrong-ip.example",
				IPAPIAttempts: []string{"wrong-ip.example"},
			},
			OpenaiTraceIP: traceIP,
			ClaudeTraceIP: traceIP,
		})
	}

	assessment := assessAPIProvider(audit.ipAPIs["wrong-ip.example"], false)
	if assessment.status != "suspected-result-error" {
		t.Fatalf("expected repeated IPAPI mismatch to be flagged, got %q", assessment.status)
	}
	if assessment.mismatchIPs != 3 || assessment.validatedIPs != 3 {
		t.Fatalf("unexpected evidence counts: %+v", assessment)
	}
}

func TestAPIAuditIgnoresCrossFamilyTraceMismatch(t *testing.T) {
	audit := newAPISourceAudit()
	for _, ip := range []string{"198.51.100.20", "198.51.100.21", "198.51.100.22"} {
		audit.Record(Result{
			IPDiagnostics: proxyutils.ProxyCountryDiagnostics{
				IP:          ip,
				IPAPISource: "dual-stack.example",
			},
			OpenaiTraceIP: "2001:4860:4860::8888",
			ClaudeTraceIP: "2001:4860:4860::8888",
		})
	}

	assessment := assessAPIProvider(audit.ipAPIs["dual-stack.example"], false)
	if assessment.validatedIPs != 0 || assessment.mismatchIPs != 0 {
		t.Fatalf("cross-family observations must not be treated as wrong IPs: %+v", assessment)
	}
}

func TestAPIAuditDeduplicatesRepeatedExitIP(t *testing.T) {
	audit := newAPISourceAudit()
	for range 5 {
		audit.Record(Result{
			IPDiagnostics: proxyutils.ProxyCountryDiagnostics{
				IP:          "198.51.100.30",
				IPAPISource: "one-ip.example",
			},
			OpenaiTraceIP: "203.0.113.30",
			ClaudeTraceIP: "203.0.113.30",
		})
	}

	assessment := assessAPIProvider(audit.ipAPIs["one-ip.example"], false)
	if assessment.uniqueIPs != 1 || assessment.mismatchIPs != 1 {
		t.Fatalf("repeated nodes sharing one exit IP must count once: %+v", assessment)
	}
	if assessment.status == "suspected-result-error" {
		t.Fatalf("one unique IP must not trigger the repeated-error status: %+v", assessment)
	}
}

func TestGeoAPIAuditRequiresIndependentMajority(t *testing.T) {
	audit := newAPISourceAudit()
	for _, ip := range []string{"198.51.100.40", "198.51.100.41", "198.51.100.42"} {
		audit.Record(Result{
			IPDiagnostics: proxyutils.ProxyCountryDiagnostics{
				IP:             ip,
				GeoAPISource:   "wrong-geo.example",
				GeoAPIAttempts: []string{"wrong-geo.example"},
				GeoAPICountry:  "CA",
			},
			Copilot:       true,
			CopilotAPI:    true,
			CopilotRegion: "US",
			DisneyRegion:  "US",
			TikTok:        "US",
		})
	}

	assessment := assessAPIProvider(audit.geoAPIs["wrong-geo.example"], false)
	if assessment.status != "suspected-result-error" || assessment.mismatchIPs != 3 {
		t.Fatalf("expected GeoAPI conflict against a strict platform majority to be flagged: %+v", assessment)
	}
}

func TestGeoAPIAuditDoesNotInventConsensus(t *testing.T) {
	audit := newAPISourceAudit()
	audit.Record(Result{
		IPDiagnostics: proxyutils.ProxyCountryDiagnostics{
			IP:             "198.51.100.50",
			GeoAPISource:   "uncertain-geo.example",
			GeoAPIAttempts: []string{"uncertain-geo.example"},
			GeoAPICountry:  "CA",
		},
		CopilotRegion: "US",
		DisneyRegion:  "GB",
	})

	assessment := assessAPIProvider(audit.geoAPIs["uncertain-geo.example"], false)
	if assessment.validatedIPs != 0 || assessment.mismatchIPs != 0 {
		t.Fatalf("without a strict independent majority, GeoAPI must not be judged: %+v", assessment)
	}
}

func TestSharedMeAPIIsNotMarkedAsDeadGeoAPIOnlyForNoSelection(t *testing.T) {
	provider := newAPIProviderAudit()
	provider.attempts = 51
	assessment := assessAPIProvider(provider, true)
	if assessment.status != "shared-me-api-not-selected-as-final-geoapi" {
		t.Fatalf("shared MeAPI endpoint should be treated separately: %+v", assessment)
	}
}

func TestAPIAuditFlagsRepeatedAttemptsWithoutAnySelectedResult(t *testing.T) {
	provider := newAPIProviderAudit()
	provider.attempts = apiAuditMinAttempts
	assessment := assessAPIProvider(provider, false)
	if assessment.status != "repeated-attempts-no-success" {
		t.Fatalf("expected an API with repeated attempts and zero selected results to be flagged: %+v", assessment)
	}
}

func TestAPIAuditExcludesCloudflareTraceFallbackFromIPAPIProviders(t *testing.T) {
	audit := newAPISourceAudit()
	audit.Record(Result{
		IPDiagnostics: proxyutils.ProxyCountryDiagnostics{
			IP:            "198.51.100.77",
			IPAPISource:   "cdn-cgi/trace (chatgpt+claude)",
			IPAPIAttempts: []string{"chatgpt+claude", "cdn-cgi/trace (chatgpt+claude)"},
		},
		OpenaiTraceIP: "198.51.100.77",
		ClaudeTraceIP: "198.51.100.77",
	})
	if len(audit.ipAPIs) != 0 {
		t.Fatalf("Cloudflare Trace fallback must not be counted as an IPAPI: %#v", audit.ipAPIs)
	}
}
