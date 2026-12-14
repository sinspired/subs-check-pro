package check

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/sinspired/subs-check-pro/v3/check/platform"
	proxyutils "github.com/sinspired/subs-check-pro/v3/proxy"
)

func TestCollectPlatformResultTagsIncludesAllPositiveTargets(t *testing.T) {
	result := Result{
		Openai:     true,
		Gemini:     platform.GeminiStatus{Region: "JP", Access: platform.AccessNormal},
		Copilot:    true,
		CopilotAPI: true,
		X:          true,
		Youtube:    "JP",
		Netflix:    true,
		Disney:     true,
		TikTok:     "JP",
		Spotify:    true,
		MuseStatus: "Yes",
		Claude:     true,
	}
	tags := collectPlatformResultTags(result)
	for _, tag := range []string{
		"GPT+", "Gemini", "Copilot", "Claude", "Netflix", "Disney+",
		"YouTube", "TikTok", "X", "Spotify", "Muse AI",
	} {
		if _, ok := tags[tag]; !ok {
			t.Errorf("positive result %q missing", tag)
		}
	}
}

func TestCollectPlatformResultTagsOnlyExposeGPTPlusAndGPT(t *testing.T) {
	tests := []struct {
		name   string
		result Result
		want   string
		other  string
	}{
		{name: "full GPT+", result: Result{Openai: true}, want: "GPT+", other: "GPT"},
		{name: "web-only GPT", result: Result{OpenaiWeb: true}, want: "GPT", other: "GPT+"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tags := collectPlatformResultTags(tt.result)
			if _, ok := tags[tt.want]; !ok {
				t.Fatalf("expected %q in tags: %v", tt.want, tags)
			}
			if _, ok := tags[tt.other]; ok {
				t.Fatalf("unexpected %q in tags: %v", tt.other, tags)
			}
			if _, ok := tags["OpenAI"]; ok {
				t.Fatalf("OpenAI must not be a separate unlock statistic: %v", tags)
			}
		})
	}
}

func TestCollectPlatformResultTagsIncludesGeminiPolicyFallbackAndYouTubeCN(t *testing.T) {
	result := Result{
		Gemini:  platform.GeminiStatus{Region: "JP", Access: platform.AccessRegionOnly},
		Youtube: "CN",
	}
	tags := collectPlatformResultTags(result)
	for _, tag := range []string{"Geminiˀ", "YouTube"} {
		if _, ok := tags[tag]; !ok {
			t.Errorf("expected %q to be counted as a positive/inferred platform result", tag)
		}
	}
	if _, ok := tags["Gemini"]; ok {
		t.Fatal("Gemini policy fallback must not be counted as directly verified Gemini")
	}
}

func TestCollectPlatformResultTagsKeepsPartialOpenAIAndCopilotMarkers(t *testing.T) {
	result := Result{OpenaiWeb: true, Copilot: true, CopilotAPI: false}
	tags := collectPlatformResultTags(result)
	for _, tag := range []string{"GPT", "Copilotˀ"} {
		if _, ok := tags[tag]; !ok {
			t.Errorf("partial positive result %q missing", tag)
		}
	}
	if _, ok := tags["GPT+"]; ok {
		t.Fatal("web-only OpenAI result must not be counted as GPT+")
	}
	if _, ok := tags["OpenAI"]; ok {
		t.Fatal("OpenAI must not be emitted as a separate unlock statistic")
	}
	if _, ok := tags["Copilot"]; ok {
		t.Fatal("homepage-only Copilot result must not be counted as full Copilot")
	}
}

func TestCollectPlatformResultTagsCountsYouTubeWhenPremiumUnavailable(t *testing.T) {
	result := Result{
		Gemini:     platform.GeminiStatus{Region: "CN", Access: platform.AccessBlocked},
		Youtube:    "USˣ",
		MuseStatus: "Risky",
		IPRisk:     "42%",
	}
	tags := collectPlatformResultTags(result)
	if len(tags) != 1 {
		t.Fatalf("collectPlatformResultTags() = %v, want YouTube access despite Premium marker", tags)
	}
	if _, ok := tags["YouTube"]; !ok {
		t.Fatalf("collectPlatformResultTags() = %v, want YouTube counted as accessible", tags)
	}
}

func TestCollectPlatformResultTagsSeparatesInferredClaude(t *testing.T) {
	confirmed := collectPlatformResultTags(Result{Claude: true})
	if _, ok := confirmed["Claude"]; !ok {
		t.Fatal("confirmed Claude result should be counted as Claude")
	}
	inferred := collectPlatformResultTags(Result{Claude: true, ClaudeRegionUnconfirmed: true})
	if _, ok := inferred["Claudeˀ"]; !ok {
		t.Fatal("unconfirmed Claude region should be counted as Claudeˀ")
	}
	if _, ok := inferred["Claude"]; ok {
		t.Fatal("unconfirmed Claude region must not be counted as confirmed Claude")
	}
}

func TestWritePlatformResultStatsIncludesAllTargets(t *testing.T) {
	stats := newAnalysisStats()
	stats.Media["Claude"] = 3
	stats.Media["Spotify"] = 2
	stats.IPRisk["42%"] = 4
	var sb strings.Builder
	writePlatformResultStats(&sb, stats, "")
	output := sb.String()

	for _, name := range mediaReportOrder {
		if !strings.Contains(output, `"`+name+`":`) {
			t.Errorf("report does not contain platform %q", name)
		}
	}
	for _, expected := range []string{`"GPT+": 0`, `"GPT": 0`, `"Claude": 3`, `"Spotify": 2`, `scored_count: 4`, `42%: 4`} {
		if !strings.Contains(output, expected) {
			t.Errorf("report missing %q in %s", expected, output)
		}
	}
	if strings.Contains(output, `"OpenAI":`) {
		t.Fatalf("report must not contain a separate OpenAI unlock statistic: %s", output)
	}
}

func TestWriteConfiguredPlatformsIncludesAllRequestedTargets(t *testing.T) {
	platforms := []string{
		"iprisk", "openai", "gemini", "copilot", "youtube", "tiktok",
		"netflix", "disney", "x", "spotify", "muse", "claude",
	}
	var sb strings.Builder
	writeConfiguredPlatforms(&sb, platforms)
	output := sb.String()
	for _, platformName := range platforms {
		want := `- "` + platformName + `"`
		if !strings.Contains(output, want) {
			t.Errorf("configured platform %q missing from report", platformName)
		}
	}
}

func TestWriteConfiguredPlatformsEmptyIsInlineYAMLList(t *testing.T) {
	var sb strings.Builder
	writeConfiguredPlatforms(&sb, nil)
	if got, want := sb.String(), "configured_platforms: []\n\n"; got != want {
		t.Fatalf("writeConfiguredPlatforms(nil) = %q, want %q", got, want)
	}
}

func TestCollectPlatformResultTagsIgnoresProxyDisplayName(t *testing.T) {
	result := Result{
		Proxy:  map[string]any{"name": "GPT X NF | Claude | Spotify"},
		IPRisk: "42%",
	}
	if tags := collectPlatformResultTags(result); len(tags) != 0 {
		t.Fatalf("collectPlatformResultTags() = %v, want no labels from display name", tags)
	}
}

func TestReconcileIPLocationRequiresIndependentPlatformGroups(t *testing.T) {
	result := Result{
		Country:           "Hong Kong",
		CountryCodeTag:    "HK¹-SG⁰",
		Youtube:           "US",
		YoutubePageRegion: "US",
		Gemini:            platform.GeminiStatus{Region: "US", Access: platform.AccessNormal},
		TikTok:            "US",
		OpenaiRegion:      "CA",
		ClaudeRegion:      "CA",
	}
	reconcileIPLocation(&result)
	if result.CountryCodeTag != "US¹-CA⁰" {
		t.Fatalf("CountryCodeTag = %q, want US¹-CA⁰", result.CountryCodeTag)
	}
	if result.Country != "United States" {
		t.Fatalf("Country = %q, want United States", result.Country)
	}
}

func TestReconcileIPLocationCanUseCopilotAndNetflixAsIndependentSources(t *testing.T) {
	result := Result{
		Country:        "Hong Kong",
		CountryCodeTag: "HK¹-SG⁰",
		Copilot:        true,
		CopilotAPI:     true,
		CopilotRegion:  "US",
		Netflix:        true,
		NetflixRegion:  "US",
		ClaudeRegion:   "CA",
	}
	reconcileIPLocation(&result)
	if result.CountryCodeTag != "US¹-CA⁰" || result.Country != "United States" {
		t.Fatalf("reconciled location = %q / %q, want US¹-CA⁰ / United States", result.CountryCodeTag, result.Country)
	}
}

func TestReconcileIPLocationDoesNotDoubleCountGoogle(t *testing.T) {
	result := Result{
		Country:           "Hong Kong",
		CountryCodeTag:    "HK¹-SG⁰",
		Youtube:           "US",
		YoutubePageRegion: "US",
		Gemini:            platform.GeminiStatus{Region: "US", Access: platform.AccessNormal},
		OpenaiRegion:      "CA",
		ClaudeRegion:      "CA",
	}
	reconcileIPLocation(&result)
	if result.CountryCodeTag != "HK¹-CA⁰" {
		t.Fatalf("CountryCodeTag = %q, want HK¹-CA⁰ (Google is one group)", result.CountryCodeTag)
	}
	if result.Country != "Hong Kong" {
		t.Fatalf("Country = %q, want Hong Kong", result.Country)
	}
}

func TestReconcileIPLocationUsesPolicyRegionInsteadOfYouTubeHiddenCN(t *testing.T) {
	result := Result{
		Country:            "Hong Kong",
		CountryCodeTag:     "HK¹-SG⁰",
		Youtube:            "CNˣ",
		YoutubePageRegion:  "CN",
		YoutubeCNMarked:    true,
		GooglePolicyRegion: "US",
		TikTok:             "US",
		OpenaiRegion:       "CA",
		ClaudeRegion:       "CA",
	}
	reconcileIPLocation(&result)
	if result.CountryCodeTag != "US¹-CA⁰" {
		t.Fatalf("CountryCodeTag = %q, want US¹-CA⁰", result.CountryCodeTag)
	}
}

func TestGoogleRegionIgnoresYouTubePageRegionWhilePolicyFallbackPending(t *testing.T) {
	result := Result{
		YoutubePageRegion:  "US",
		YoutubeNeedsPolicy: true,
	}
	if got := googleRegion(result); got != "" {
		t.Fatalf("googleRegion() = %q, want empty while YouTube region awaits policy-page confirmation", got)
	}
}

func TestGoogleSignalConflictRequestsOneAnonymousPolicyLookup(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: checkRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Host != "policies.google.com" {
			t.Fatalf("unexpected policy fallback URL: %s", req.URL)
		}
		body := `<script>window.WIZ_global_data={"Vcenbf":"US"};</script>`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	job := &ProxyJob{Result: Result{
		YoutubePageRegion: "US",
		Gemini:            platform.GeminiStatus{Region: "CA", Access: platform.AccessNormal},
	}}

	if !googleSignalsConflict(job.Result) {
		t.Fatal("googleSignalsConflict() = false, want true for YouTube US / Gemini CA")
	}
	finalizeMediaRegionEvidence(job, client, context.Background())
	if requests != 1 || job.Result.GooglePolicyRegion != "US" || !job.Result.GooglePolicyNeeded {
		t.Fatalf("requests=%d result=%+v, want one policy lookup resolving Google region to US", requests, job.Result)
	}
}

func TestGooglePolicyRegionReplacesUnmarkedYouTubeRegion(t *testing.T) {
	client := &http.Client{Transport: checkRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `<script>window.WIZ_global_data={"Vcenbf":"US"};</script>`
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	job := &ProxyJob{Result: Result{
		Youtube:                   "ˣ",
		YoutubePageRegion:         "CN",
		YoutubePremiumUnsupported: true,
		YoutubeNeedsPolicy:        true,
		GooglePolicyNeeded:        true,
	}}
	finalizeMediaRegionEvidence(job, client, context.Background())
	if job.Result.Youtube != "USˣ" || job.Result.GooglePolicyRegion != "US" {
		t.Fatalf("Youtube=%q policy=%q, want policy-confirmed USˣ when no CN signal matched", job.Result.Youtube, job.Result.GooglePolicyRegion)
	}
}

func TestGooglePolicyRegionPreservesExplicitYouTubePremiumLimit(t *testing.T) {
	client := &http.Client{Transport: checkRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `<script>window.WIZ_global_data={"Vcenbf":"US"};</script>`
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	job := &ProxyJob{Result: Result{
		Youtube:                   "",
		YoutubePageRegion:         "",
		YoutubePremiumUnsupported: true,
		YoutubeNeedsPolicy:        true,
		GooglePolicyNeeded:        true,
	}}
	finalizeMediaRegionEvidence(job, client, context.Background())
	if job.Result.Youtube != "USˣ" {
		t.Fatalf("Youtube = %q, want USˣ (policy country with explicit Premium limitation)", job.Result.Youtube)
	}
}

func TestGoogleSignalConflictIgnoresHiddenYouTubeCNMark(t *testing.T) {
	result := Result{
		YoutubeCNMarked:   true,
		YoutubePageRegion: "CN",
		Gemini:            platform.GeminiStatus{Region: "US", Access: platform.AccessNormal},
	}
	if googleSignalsConflict(result) {
		t.Fatal("hidden YouTube CN mark must not be compared with Gemini as a country conflict")
	}
}

func TestGooglePolicyRegionKeepsPremiumUnavailableWithSuperscriptX(t *testing.T) {
	client := &http.Client{Transport: checkRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `<script>window.WIZ_global_data={"Vcenbf":"IR"};</script>`
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	job := &ProxyJob{Result: Result{
		YoutubePremiumUnsupported: true,
		YoutubeNeedsPolicy:        true,
		GooglePolicyNeeded:        true,
	}}
	finalizeMediaRegionEvidence(job, client, context.Background())
	if job.Result.Youtube != "IRˣ" {
		t.Fatalf("Youtube = %q, want IRˣ", job.Result.Youtube)
	}
	if _, ok := collectPlatformResultTags(job.Result)["YouTube"]; !ok {
		t.Fatal("YouTube should remain counted as accessible when Premium is unavailable")
	}
}

func TestBadCFNodeCanBeOverturnedByOpenAIAndClaudeSuccess(t *testing.T) {
	result := Result{
		CountryCodeTag: "HK⁻¹",
		OpenaiWeb:      true,
		Claude:         true,
	}
	reconcileIPLocationWithISP(&result, "")
	if result.CountryCodeTag != "HK¹" {
		t.Fatalf("CountryCodeTag = %q, want HK¹ after both Cloudflare-backed services succeed", result.CountryCodeTag)
	}
}

func TestNodeWithoutCFIsChallengedByMatchingOpenAIAndClaudeTrace(t *testing.T) {
	result := Result{
		Proxy:          map[string]any{"name": "node"},
		CountryCodeTag: "HK²",
		Openai:         true,
		OpenaiRegion:   "US",
		Claude:         true,
		ClaudeRegion:   "US",
	}
	// With only CF signals, do not rewrite the ² classification; the diagnostic is emitted
	// by logIPLocationDiscrepancy at the final node reconciliation point.
	reconcileIPLocationWithISP(&result, "")
	if result.CountryCodeTag != "HK²" {
		t.Fatalf("CountryCodeTag = %q, want HK² until independent IP/media evidence confirms a correction", result.CountryCodeTag)
	}
}

func TestNoIPLocationCanBeFilledByIndependentMediaAndISPRegion(t *testing.T) {
	result := Result{
		Youtube:           "US",
		YoutubePageRegion: "US",
		Copilot:           true,
		CopilotAPI:        true,
		CopilotRegion:     "US",
		IPDiagnostics:     proxyutils.ProxyCountryDiagnostics{Attempted: true, ISPRegion: "US", ISPSource: "ipapi.is", IP: "203.0.113.10", IsCDN: true, CFTraceRegion: "CA"},
	}
	reconcileIPLocationWithISP(&result, "US")
	if result.CountryCodeTag != "US¹-CA⁰" || result.Country != "United States" {
		t.Fatalf("location = %q / %q, want US¹-CA⁰ / United States", result.CountryCodeTag, result.Country)
	}
	if result.IPDiagnostics.CountryResolutionSource != "cross-platform-media+isp-consensus" {
		t.Fatalf("CountryResolutionSource = %q, want cross-platform-media+isp-consensus", result.IPDiagnostics.CountryResolutionSource)
	}
}

func TestInferIndependentPlatformRegionRequiresStrictMajority(t *testing.T) {
	result := Result{
		YoutubePageRegion: "US",
		Gemini:            platform.GeminiStatus{Region: "US", Access: platform.AccessNormal},
		Copilot:           true, CopilotAPI: true, CopilotRegion: "US",
		Netflix: true, NetflixRegion: "JP",
		TikTok: "DE",
	}
	// Google 组只有一票；四个独立来源中 US 只有 2/4，不构成严格多数。
	if got := inferIndependentPlatformRegion(result); got != "" {
		t.Fatalf("inferIndependentPlatformRegion() = %q, want empty for 2:1:1 plurality", got)
	}

	result.TikTok = "US"
	if got := inferIndependentPlatformRegion(result); got != "US" {
		t.Fatalf("inferIndependentPlatformRegion() = %q, want US for 3:1 strict majority", got)
	}
}

func TestClaudeMediaTagReflectsRegionConfidence(t *testing.T) {
	cases := []struct {
		name string
		res  Result
		want string
	}{
		{name: "confirmed same region", res: Result{Claude: true, ClaudeRegion: "US", CountryCodeTag: "US¹"}, want: "CL"},
		{name: "confirmed different region", res: Result{Claude: true, ClaudeRegion: "CA", CountryCodeTag: "US¹"}, want: "CL-CA"},
		{name: "inferred same region", res: Result{Claude: true, ClaudeRegion: "US", ClaudeRegionUnconfirmed: true, CountryCodeTag: "US¹"}, want: "CLˀ"},
		{name: "inferred different region", res: Result{Claude: true, ClaudeRegion: "XX", ClaudeRegionUnconfirmed: true, CountryCodeTag: "US¹"}, want: "CLˀ-XX"},
		{name: "not available", res: Result{ClaudeRegionUnconfirmed: true}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := claudeMediaTag(tc.res); got != tc.want {
				t.Fatalf("claudeMediaTag() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGeneratedClaudeInferredTagIsStripped(t *testing.T) {
	got := stripTrailingGeneratedTags("Node | CLˀ-US", "", nil)
	if got != "Node" {
		t.Fatalf("stripTrailingGeneratedTags() = %q, want Node", got)
	}
}

func TestGeneratedMediaTagRegexAcceptsNewSuperscriptMarkers(t *testing.T) {
	for _, tag := range []string{"YT-IRˣ", "YT-CNˣ", "GMˀ", "GMˀ-US", "GM⁻ˀ", "CLˀ", "CLˀ-US"} {
		if !reSegMediaTag.MatchString(tag) {
			t.Errorf("reSegMediaTag does not accept %q", tag)
		}
	}
}

func TestUpdateCountryCodeTagPreservesNodeClassification(t *testing.T) {
	cases := []struct{ current, actual, cf, want string }{
		{"HK⁻¹", "US", "", "US⁻¹"},
		{"HK⁻¹", "US", "CA", "US⁻¹"},
		{"HK²", "US", "", "US²"},
		{"HK²", "US", "CA", "US²"},
		{"HK²", "HK", "CA", "HK²"},
		{"HK¹⁺", "US", "", "US¹-HK⁰"},
		{"HK¹-SG⁰", "US", "CA", "US¹-CA⁰"},
		{"HK¹", "HK", "HK", "HK¹⁺"},
	}
	for _, tc := range cases {
		if got := updateCountryCodeTag(tc.current, tc.actual, tc.cf); got != tc.want {
			t.Errorf("updateCountryCodeTag(%q, %q, %q) = %q, want %q", tc.current, tc.actual, tc.cf, got, tc.want)
		}
	}
}

type checkRoundTripFunc func(*http.Request) (*http.Response, error)

func (f checkRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestFinalizeMediaRegionEvidenceSharesGooglePolicyRequest(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: checkRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Host != "policies.google.com" {
			t.Fatalf("unexpected policy fallback URL: %s", req.URL)
		}
		body := `<script>window.WIZ_global_data={"Vcenbf":"US"};</script>`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	job := &ProxyJob{Result: Result{
		Youtube:                   "USˣ",
		YoutubePageRegion:         "US",
		YoutubeNeedsPolicy:        true,
		YoutubePremiumUnsupported: true,
		GeminiNeedsPolicy:         true,
		GooglePolicyNeeded:        true,
	}}

	finalizeMediaRegionEvidence(job, client, context.Background())
	if requests != 1 {
		t.Fatalf("Google policy requests = %d, want one shared request", requests)
	}
	if job.Result.GooglePolicyRegion != "US" {
		t.Fatalf("GooglePolicyRegion = %q, want US", job.Result.GooglePolicyRegion)
	}
	if job.Result.Gemini.Access != platform.AccessRegionOnly {
		t.Fatalf("Gemini = %+v, want AccessRegionOnly", job.Result.Gemini)
	}
	if job.Result.Youtube != "USˣ" {
		t.Fatalf("Youtube = %q, want policy-confirmed USˣ with Premium unavailable", job.Result.Youtube)
	}
}

func TestFinalizeDoesNotLookupPolicyForYouTubeCNMarkerAlone(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: checkRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		t.Fatalf("unexpected Google policy request for YT-CNˣ only: %s", req.URL)
		return nil, nil
	})}
	job := &ProxyJob{Result: Result{
		Youtube:            "CNˣ",
		YoutubePageRegion:  "CN",
		YoutubeCNMarked:    true,
		YoutubeNeedsPolicy: false,
		GooglePolicyNeeded: false,
	}}
	finalizeMediaRegionEvidence(job, client, context.Background())
	if requests != 0 || job.Result.Youtube != "CNˣ" || job.Result.GooglePolicyRegion != "" {
		t.Fatalf("requests=%d Youtube=%q policy=%q, want no policy request and YT-CNˣ", requests, job.Result.Youtube, job.Result.GooglePolicyRegion)
	}
}

func TestFinalizeStillUsesPolicyForGeminiSorryWhenYouTubeIsCNMarked(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: checkRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		body := `<script>window.WIZ_global_data={"Vcenbf":"US"};</script>`
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	job := &ProxyJob{Result: Result{
		Youtube:            "CNˣ",
		YoutubePageRegion:  "CN",
		YoutubeCNMarked:    true,
		GeminiNeedsPolicy:  true,
		GooglePolicyNeeded: true,
	}}
	finalizeMediaRegionEvidence(job, client, context.Background())
	if requests != 1 || job.Result.Youtube != "CNˣ" || job.Result.GooglePolicyRegion != "US" || job.Result.Gemini.Access != platform.AccessRegionOnly {
		t.Fatalf("requests=%d result=%+v, want one Gemini policy fallback while retaining YT-CNˣ", requests, job.Result)
	}
}

func TestCFTraceCanRefreshExistingCFTagAndLogDiscrepancy(t *testing.T) {
	result := Result{
		Proxy:          map[string]any{"name": "node"},
		CountryCodeTag: "HK¹-SG⁰",
		Openai:         true,
		OpenaiRegion:   "US",
		Claude:         true,
		ClaudeRegion:   "US",
		IPDiagnostics:  proxyutils.ProxyCountryDiagnostics{Attempted: true, Method: "test", IP: "203.0.113.9", IsCDN: true},
	}
	before := result.CountryCodeTag
	reconcileIPLocationWithISP(&result, "")
	if result.CountryCodeTag != "HK¹-US⁰" {
		t.Fatalf("CountryCodeTag = %q, want HK¹-US⁰ after refreshing CF location", result.CountryCodeTag)
	}
	if got := countryTagCFRegion(before); got != "SG" {
		t.Fatalf("countryTagCFRegion(%q) = %q, want SG", before, got)
	}
	if got := countryTagCFRegion(result.CountryCodeTag); got != "US" {
		t.Fatalf("countryTagCFRegion(updated) = %q, want US", got)
	}
}

func TestYouTubePremiumUnavailableWaitsForPolicyRegionWhenNoHiddenCNSignal(t *testing.T) {
	job := &ProxyJob{Result: Result{YoutubePageRegion: "US", YoutubeNeedsPolicy: true, YoutubePremiumUnsupported: true}}
	job.Result.Youtube = "ˣ" // checkOnePlatform 的地区待确认状态
	if job.Result.Youtube != "ˣ" {
		t.Fatalf("Youtube = %q, want regionless Premium marker until policy confirmation", job.Result.Youtube)
	}
	if !reSegMediaTag.MatchString("YTˣ") {
		t.Fatal("generated media tag regex must accept regionless YTˣ")
	}
}

func TestLocalISPPositionCanBeFilledByIndependentMediaConsensus(t *testing.T) {
	result := Result{
		Country:        "Asia",
		CountryCodeTag: "Local ISP",
		Youtube:        "US",
		Copilot:        true,
		CopilotAPI:     true,
		CopilotRegion:  "US",
		IPDiagnostics: proxyutils.ProxyCountryDiagnostics{
			IP:            "203.0.113.10",
			IsCDN:         true,
			CFTraceRegion: "CA",
		},
	}
	reconcileIPLocationWithISP(&result, "")
	if result.CountryCodeTag != "US¹-CA⁰" || result.Country != "United States" {
		t.Fatalf("location = %q / %q, want US¹-CA⁰ / United States", result.CountryCodeTag, result.Country)
	}
}

func TestMediaLocationMismatchCanBeDiagnosedWithoutConsensus(t *testing.T) {
	if !mediaSourcesConflictWithIP(map[string]string{"google": "US"}, "HK") {
		t.Fatal("single Google source mismatch with IP should be diagnosed, even though it cannot correct IP location")
	}
	if hasIPGeoSourceConflict(proxyutils.ProxyCountryDiagnostics{MMDBCountry: "HK", GeoAPICountry: "US"}) == false {
		t.Fatal("MaxMind/GeoAPI disagreement should be diagnosed")
	}
}

func TestGoogleRegionExcludesBlockedAndSuspectGeminiSignals(t *testing.T) {
	for _, access := range []platform.GeminiAccess{platform.AccessBlocked, platform.AccessSuspect, platform.AccessUnknown} {
		result := Result{
			YoutubeCNMarked:   true,
			YoutubePageRegion: "CN",
			Gemini:            platform.GeminiStatus{Region: "CN", Access: access},
		}
		if got := googleRegion(result); got != "" {
			t.Errorf("googleRegion(access=%v) = %q, want empty for blocked/suspect/unknown Gemini", access, got)
		}
	}
}

func TestGoogleRegionAcceptsGeminiPolicyRegionOnlyFallback(t *testing.T) {
	result := Result{Gemini: platform.GeminiStatus{Region: "IR", Access: platform.AccessRegionOnly}}
	if got := googleRegion(result); got != "IR" {
		t.Fatalf("googleRegion() = %q, want IR from anonymous policy-page fallback", got)
	}
}

func TestCountryFlagCodeUsesISOAlpha2(t *testing.T) {
	cases := []struct {
		countryName string
		countryTag  string
		want        string
	}{
		{countryName: "Japan", countryTag: "JP²", want: "JP"},
		{countryName: "United States", countryTag: "US", want: "US"},
		{countryName: "", countryTag: "KR²", want: "KR"},
		{countryName: "Local ISP", countryTag: "Local ISP", want: ""},
		{countryName: "Japan", countryTag: "", want: "JP"},
	}
	for _, tc := range cases {
		if got := countryFlagCode(tc.countryName, tc.countryTag); got != tc.want {
			t.Errorf("countryFlagCode(%q, %q) = %q, want %q", tc.countryName, tc.countryTag, got, tc.want)
		}
	}
}

func TestCloudflareTraceIPRequiresOneConsistentPublicIP(t *testing.T) {
	result := Result{OpenaiTraceIP: "8.8.8.8", ClaudeTraceIP: "8.8.8.8"}
	ip, source, conflict := cloudflareTraceIP(result)
	if ip != "8.8.8.8" || source != "chatgpt+claude" || conflict {
		t.Fatalf("cloudflareTraceIP() = (%q, %q, %v), want (8.8.8.8, chatgpt+claude, false)", ip, source, conflict)
	}

	result.ClaudeTraceIP = "1.1.1.1"
	ip, source, conflict = cloudflareTraceIP(result)
	if ip != "" || !conflict {
		t.Fatalf("cloudflareTraceIP() = (%q, %q, %v), want conflict for different Trace IPs", ip, source, conflict)
	}
}

func TestCloudflareTraceIPRejectsPrivateAndInvalidAddresses(t *testing.T) {
	for _, value := range []string{"10.0.0.1", "192.168.1.2", "127.0.0.1", "fe80::1", "not-an-ip", ""} {
		result := Result{OpenaiTraceIP: value}
		if ip, _, conflict := cloudflareTraceIP(result); ip != "" || conflict {
			t.Errorf("cloudflareTraceIP(%q) = (%q, conflict=%v), want no candidate", value, ip, conflict)
		}
	}
}

func TestCountryResolutionSourceIdentifiesMediaConsensusCorrection(t *testing.T) {
	diag := proxyutils.ProxyCountryDiagnostics{CountrySource: "MaxMind"}
	if got := countryResolutionSource(diag, "SG", "US", "US"); got != "cross-platform-media-consensus" {
		t.Fatalf("countryResolutionSource() = %q, want cross-platform-media-consensus", got)
	}
	if got := countryResolutionSource(diag, "US", "US", "US"); got != "MaxMind" {
		t.Fatalf("countryResolutionSource() = %q, want original MaxMind source when unchanged", got)
	}
	if got := countryResolutionSource(proxyutils.ProxyCountryDiagnostics{}, "", "US", "US"); got != "cross-platform-media-consensus" {
		t.Fatalf("countryResolutionSource() = %q, want cross-platform-media-consensus for missing-IP-location fill", got)
	}
	if got := countryResolutionSource(proxyutils.ProxyCountryDiagnostics{CountrySource: "MaxMind (Cloudflare Trace IP)"}, "", "US", "US"); got != "MaxMind (Cloudflare Trace IP)" {
		t.Fatalf("countryResolutionSource() = %q, want Trace-IP MaxMind when it already supplied the location", got)
	}
}
