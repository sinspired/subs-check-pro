package platform

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func mockResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        make(http.Header),
		Body:          io.NopCloser(strings.NewReader(body)),
		Request:       req,
		ContentLength: int64(len(body)),
	}
}

func TestCheckDisneyDetailed(t *testing.T) {
	for _, tc := range []struct {
		name        string
		region      string
		supported   bool
		wantUnlock  bool
		wantBlocked bool
	}{
		{name: "supported", region: "US", supported: true, wantUnlock: true},
		{name: "unsupported", region: "US", supported: false},
		{name: "japan exception", region: "JP", supported: false, wantUnlock: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/devices":
					if req.Header.Get("Authorization") == "" {
						t.Fatal("devices request is missing Authorization")
					}
					return mockResponse(req, http.StatusOK, `{"assertion":"test-assertion"}`), nil
				case "/token":
					if req.Header.Get("Authorization") == "" {
						t.Fatal("token request is missing Authorization")
					}
					return mockResponse(req, http.StatusOK, `{"refresh_token":"test-refresh"}`), nil
				case "/graph/v1/device/graphql":
					if req.Header.Get("Authorization") == "" {
						t.Fatal("GraphQL request is missing Authorization")
					}
					body := `{"extensions":{"sdk":{"session":{"location":{"countryCode":"` + tc.region + `"},"inSupportedLocation":` + map[bool]string{true: "true", false: "false"}[tc.supported] + `}}}}`
					return mockResponse(req, http.StatusOK, body), nil
				default:
					t.Fatalf("unexpected request: %s", req.URL)
					return nil, errors.New("unexpected request")
				}
			})}

			result, err := CheckDisneyDetailed(client)
			if err != nil {
				t.Fatalf("CheckDisneyDetailed() error = %v", err)
			}
			if result.Unlocked != tc.wantUnlock {
				t.Fatalf("Unlocked = %v, want %v", result.Unlocked, tc.wantUnlock)
			}
			if result.Unsupported != (!tc.supported && tc.region != "JP") {
				t.Fatalf("Unsupported = %v, want %v", result.Unsupported, !tc.supported && tc.region != "JP")
			}
			if result.Banned != tc.wantBlocked {
				t.Fatalf("Banned = %v, want %v", result.Banned, tc.wantBlocked)
			}
			if result.Region != tc.region {
				t.Fatalf("Region = %q, want %q", result.Region, tc.region)
			}
		})
	}
}

func TestCheckDisneyDetectsBannedIP(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusForbidden, `{"error":"forbidden-location"}`), nil
	})}

	result, err := CheckDisneyDetailed(client)
	if err != nil {
		t.Fatalf("CheckDisneyDetailed() error = %v", err)
	}
	if !result.Banned || result.Unlocked || result.Unsupported {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestCheckDisneyGeneric403RemainsUnknown(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusForbidden, `Access denied`), nil
	})}

	result, err := CheckDisneyDetailed(client)
	if err == nil || result.Banned || result.Unlocked || result.Unsupported {
		t.Fatalf("CheckDisneyDetailed() = (%+v, %v), want Unknown without regional ban", result, err)
	}
}

func TestCheckNetflixDetailedUsesOneTitle(t *testing.T) {
	var requests []string
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req.URL.Path)
		return mockResponse(req, http.StatusOK, `<title>LEGO Ninjago</title><meta property="og:title" content="LEGO Ninjago">`), nil
	})}

	result, err := CheckNetflixDetailed(client)
	if err != nil {
		t.Fatalf("CheckNetflixDetailed() error = %v", err)
	}
	if !result.RegionalCatalog || result.OriginalAvailable {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(requests) != 1 || requests[0] != "/title/81280792" {
		t.Fatalf("requests = %v, want one request to the regional title", requests)
	}
}

func TestCheckNetflixRejectsUnrelatedRedirectEvenWhenTitleNameAppears(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := mockResponse(req, http.StatusOK, `<title>LEGO Ninjago</title>`)
		finalReq := req.Clone(context.Background())
		finalReq.URL, _ = url.Parse("https://example.com/title/81280792")
		resp.Request = finalReq
		return resp, nil
	})}
	result, err := CheckNetflixDetailed(client)
	if err == nil || result.RegionalCatalog {
		t.Fatalf("CheckNetflixDetailed() = (%+v, %v), want unrecognized redirect", result, err)
	}
}

func TestCheckNetflixUnavailableSample(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `Oh no! This title currently isn't available to watch in your country.`), nil
	})}

	result, err := CheckNetflixDetailed(client)
	if err != nil {
		t.Fatalf("CheckNetflixDetailed() error = %v", err)
	}
	if result.RegionalCatalog {
		t.Fatalf("RegionalCatalog = true for unavailable title: %+v", result)
	}
}

func TestCheckNetflixDoesNotTreatHTTPErrorAsRegionRestriction(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusForbidden, `Access denied`), nil
	})}

	result, err := CheckNetflixDetailed(client)
	if err == nil {
		t.Fatal("expected HTTP error for unconfirmed title sample")
	}
	if result.RegionalCatalog {
		t.Fatalf("RegionalCatalog = true on HTTP error: %+v", result)
	}
}

func TestCheckNetflixExplicitRegionRestrictionOn403(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusForbidden, `This title currently isn't available to watch in your country.`), nil
	})}

	result, err := CheckNetflixDetailed(client)
	if err != nil || result.RegionalCatalog {
		t.Fatalf("CheckNetflixDetailed() = (%+v, %v), want explicit regional restriction", result, err)
	}
}

func TestCheckYoutubeUsesAllPositiveMarkers(t *testing.T) {
	for _, marker := range []string{
		"Ad-free videos and music",
		`"browseId":"SPunlimited"`,
	} {
		t.Run(marker, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/premium" || req.URL.Query().Get("hl") != "en" {
					t.Fatalf("unexpected URL: %s", req.URL)
				}
				if req.Header.Get("Cookie") != "" {
					t.Fatal("YouTube request should not send a static visitor cookie")
				}
				return mockResponse(req, http.StatusOK, `"INNERTUBE_CONTEXT_GL":"US" <div>`+marker+`</div>`), nil
			})}

			result, err := CheckYoutubeDetailed(client)
			if err != nil {
				t.Fatalf("CheckYoutubeDetailed() error = %v", err)
			}
			if result.Region != "US" || !result.Premium {
				t.Fatalf("result = %+v, want US / Premium", result)
			}
		})
	}
}

func TestCheckYoutubeKeepsRegionWithoutPremiumMarker(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `"INNERTUBE_CONTEXT_GL":"FI"`), nil
	})}

	result, err := CheckYoutubeDetailed(client)
	if err != nil {
		t.Fatalf("CheckYoutubeDetailed() error = %v", err)
	}
	if result.Region != "FI" || result.Premium || !result.Unsupported || !result.NeedPolicyLookup {
		t.Fatalf("result = %+v, want FIˣ with policy lookup because the page is accessible but Premium is unavailable", result)
	}
	legacy, err := CheckYoutube(client)
	if err != nil || legacy != "FIˣ" {
		t.Fatalf("CheckYoutube() = (%q, %v), want FIˣ", legacy, err)
	}
}

func TestCheckYoutubeProductNameAloneDoesNotProvePremiumAvailability(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `"INNERTUBE_CONTEXT_GL":"US"<a>YouTube Premium</a>`), nil
	})}

	result, err := CheckYoutubeDetailed(client)
	if err != nil {
		t.Fatalf("CheckYoutubeDetailed() error = %v", err)
	}
	if result.Premium || !result.Unsupported || !result.NeedPolicyLookup {
		t.Fatalf("result = %+v, want YouTube page without a Premium capability marker to be ˣ and trigger policy fallback", result)
	}
}

func TestCheckYoutubePolicyFallbackDoesNotRequirePageRegion(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `<html><title>YouTube Premium</title><script>ytcfg.set({})</script><body>Welcome</body></html>`), nil
	})}

	result, err := CheckYoutubeDetailed(client)
	if err != nil {
		t.Fatalf("CheckYoutubeDetailed() error = %v", err)
	}
	if result.Region != "" || !result.Unsupported || !result.NeedPolicyLookup {
		t.Fatalf("result = %+v, want policy fallback and ˣ even without a parsed page region", result)
	}
}

func TestCheckYoutubePremiumSuccessStillUsesPolicyFallbackWhenRegionMissing(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `<script>ytcfg.set({})</script><div>Ad-free videos and music</div>`), nil
	})}
	result, err := CheckYoutubeDetailed(client)
	if err != nil {
		t.Fatalf("CheckYoutubeDetailed() error = %v", err)
	}
	if !result.Premium || result.Region != "" || !result.NeedPolicyLookup || result.Unsupported {
		t.Fatalf("result = %+v, want Premium success plus policy lookup for missing country, without ˣ", result)
	}
}

func TestCheckYoutubeLegacyResultUsesSuperscriptXForPremiumUnavailable(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `"INNERTUBE_CONTEXT_GL":"IR" <div>Premium is not available in your country</div>`), nil
	})}
	got, err := CheckYoutube(client)
	if err != nil {
		t.Fatalf("CheckYoutube() error = %v", err)
	}
	if got != "IRˣ" {
		t.Fatalf("CheckYoutube() = %q, want IRˣ", got)
	}
}

func TestCheckYoutubeMarksUnsupportedRegion(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `"INNERTUBE_CONTEXT_GL":"CN"`), nil
	})}

	result, err := CheckYoutubeDetailed(client)
	if err != nil {
		t.Fatalf("CheckYoutubeDetailed() error = %v", err)
	}
	if result.Region != "CN" || !result.Unsupported {
		t.Fatalf("result = %+v, want CN / Unsupported", result)
	}
}

func TestCheckYoutubeKeepsCNAsAccessibleWithoutPremiumAds(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `"INNERTUBE_CONTEXT_GL":"CN"`), nil
	})}
	result, err := CheckYoutubeDetailed(client)
	if err != nil {
		t.Fatalf("CheckYoutubeDetailed() error = %v", err)
	}
	if result.Region != "CN" || !result.Unsupported || result.Premium || !result.NeedPolicyLookup {
		t.Fatalf("result = %+v, want CN accessible, Premium unavailable, and policy fallback without a hidden marker", result)
	}
	legacy, err := CheckYoutube(client)
	if err != nil || legacy != "CNˣ" {
		t.Fatalf("CheckYoutube() = (%q, %v), want CNˣ", legacy, err)
	}
}

func TestCheckYoutubeMarksGoogleCNRerouteAsHiddenCN(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := mockResponse(req, http.StatusFound, "")
		resp.Header.Set("Location", "https://www.google.cn/")
		return resp, nil
	})}
	result, err := CheckYoutubeDetailed(client)
	if err != nil || result.Region != "CN" || !result.CNMarked || result.NeedPolicyLookup {
		t.Fatalf("CheckYoutubeDetailed() = (%+v, %v), want hidden CN mark without YouTube policy lookup", result, err)
	}
}

func TestCheckYoutubeDetectsCNSignalsWhenPageRegionLooksNormal(t *testing.T) {
	for _, marker := range []string{
		`<a href="https://www.google.cn/">Google</a>`,
		`"gl" : "CN"`,
		`https://www.youtube.com/unsupported_browser`,
	} {
		t.Run(marker, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return mockResponse(req, http.StatusOK, `"INNERTUBE_CONTEXT_GL":"US"`+marker), nil
			})}
			result, err := CheckYoutubeDetailed(client)
			if err != nil || result.Region != "CN" || !result.CNMarked || result.NeedPolicyLookup {
				t.Fatalf("CheckYoutubeDetailed() = (%+v, %v), want hidden CN mark without YouTube policy lookup", result, err)
			}
		})
	}
}

func TestCheckYoutubeMarksUnsupportedBrowserRedirectAsHiddenCN(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := mockResponse(req, http.StatusFound, "")
		resp.Header.Set("Location", "https://www.youtube.com/unsupported_browser")
		return resp, nil
	})}
	result, err := CheckYoutubeDetailed(client)
	if err != nil || !result.CNMarked || result.Region != "CN" || result.NeedPolicyLookup {
		t.Fatalf("CheckYoutubeDetailed() = (%+v, %v), want hidden CN marker without YouTube policy lookup", result, err)
	}
}

func TestCheckYoutubeMarksCNSignalEvenWhenPageRegionIsAlreadyCN(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `"INNERTUBE_CONTEXT_GL":"CN" "gl":"CN"`), nil
	})}
	result, err := CheckYoutubeDetailed(client)
	if err != nil || result.Region != "CN" || !result.CNMarked {
		t.Fatalf("CheckYoutubeDetailed() = (%+v, %v), want CN hidden-mark flag", result, err)
	}
}

func TestCheckYoutubeDoesNotTreatConsentPageAsPremium(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `<title>Before you continue to YouTube</title><div>Consent</div>`), nil
	})}

	result, err := CheckYoutubeDetailed(client)
	if err != nil {
		t.Fatalf("CheckYoutubeDetailed() error = %v", err)
	}
	if result.Premium || result.Region != "" {
		t.Fatalf("result = %+v, want unknown consent page", result)
	}
}

func TestCheckOpenAIAcceptsExpectedIOSRootDCMarkerOn403(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "ios.chat.openai.com" || req.URL.Path != "/" {
			t.Fatalf("unexpected request URL: %s", req.URL)
		}
		return mockResponse(req, http.StatusForbidden, `{"cf_details":"Request is not allowed. Please try again later.","type":"dc"}`), nil
	})}

	ok, err := CheckClient(client)
	if err != nil || !ok {
		t.Fatalf("CheckClient() = (%v, %v), want (true, nil) for the expected type=dc marker", ok, err)
	}
}

func TestCheckOpenAIGeneric403UsesHomepageFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{name: "explicitly available", body: `{"cookie_consent_required":false}`, want: true},
		{name: "homepage reachable but marker missing", body: `<html><title>ChatGPT</title></html>`, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Host {
				case "ios.chat.openai.com":
					return mockResponse(req, http.StatusForbidden, `{"cf_details":"Access denied","type":"unknown"}`), nil
				case "chatgpt.com":
					return mockResponse(req, http.StatusOK, tc.body), nil
				default:
					t.Fatalf("unexpected request host: %s", req.URL.Host)
					return nil, errors.New("unexpected host")
				}
			})}
			ok, err := CheckClient(client)
			if err != nil || ok != tc.want {
				t.Fatalf("CheckClient() = (%v, %v), want (%v, nil)", ok, err, tc.want)
			}
		})
	}
}

func TestCheckOpenAIKeepsPositiveClientWhenCookieAPIIsRateLimited(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == "api.openai.com":
			return mockResponse(req, http.StatusTooManyRequests, "rate limited"), nil
		case req.URL.Host == "ios.chat.openai.com" && req.URL.Path == "/":
			return mockResponse(req, http.StatusForbidden, `{"cf_details":"Request is not allowed. Please try again later.","type":"dc"}`), nil
		case req.URL.Host == "ios.chat.openai.com" && req.URL.Path == "/public-api/mobile/server_status/v1":
			return mockResponse(req, http.StatusOK, `{"status":"normal","message":null,"button_url":null,"button_title":null}`), nil
		default:
			t.Fatalf("unexpected OpenAI URL: %s", req.URL)
			return nil, errors.New("unexpected URL")
		}
	})}

	cookiesOK, clientOK, err := CheckOpenAI(client)
	if err != nil || cookiesOK || !clientOK {
		t.Fatalf("CheckOpenAI() = (%v, %v, %v), want (false, true, nil)", cookiesOK, clientOK, err)
	}
}

func TestCheckOpenAIStatusDiagnosticDoesNotOverridePrimaryResult(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Host == "api.openai.com":
			return mockResponse(req, http.StatusTooManyRequests, "rate limited"), nil
		case req.URL.Host == "ios.chat.openai.com" && req.URL.Path == "/":
			return mockResponse(req, http.StatusForbidden, `{"cf_details":"Request is not allowed. Please try again later.","type":"dc"}`), nil
		case req.URL.Host == "ios.chat.openai.com" && req.URL.Path == "/public-api/mobile/server_status/v1":
			return mockResponse(req, http.StatusServiceUnavailable, "temporary diagnostic failure"), nil
		default:
			t.Fatalf("unexpected OpenAI URL: %s", req.URL)
			return nil, errors.New("unexpected URL")
		}
	})}

	cookiesOK, clientOK, err := CheckOpenAI(client)
	if err != nil || cookiesOK || !clientOK {
		t.Fatalf("CheckOpenAI() = (%v, %v, %v), want (false, true, nil)", cookiesOK, clientOK, err)
	}
}

func TestCheckOpenAIClientRequiresExpectedDCJSONMarker(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `{"cf_details":"Request is not allowed. Please try again later.","type":"dc"}`), nil
	})}
	ok, err := CheckClient(client)
	if err != nil || !ok {
		t.Fatalf("CheckClient() = (%v, %v), want (true, nil)", ok, err)
	}

	client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `request is not allowed. please try again later.`), nil
	})
	ok, err = CheckClient(client)
	if err == nil || ok {
		t.Fatalf("CheckClient() = (%v, %v), want unknown-response error for a non-JSON marker", ok, err)
	}

	client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `<html>generic page</html>`), nil
	})
	ok, err = CheckClient(client)
	if err == nil || ok {
		t.Fatalf("CheckClient() = (%v, %v), want unknown-response error", ok, err)
	}
}

func TestCheckOpenAIServerStatusDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{name: "normal", body: `{"status":"normal","message":null,"button_url":null,"button_title":null}`, want: true},
		{name: "unsupported country", body: `{"error":{"message":"OpenAI services are not available in your country or region.","error_type":"unsupported_country"}}`, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "ios.chat.openai.com" || req.URL.Path != "/public-api/mobile/server_status/v1" {
					t.Fatalf("unexpected server_status URL: %s", req.URL)
				}
				return mockResponse(req, http.StatusOK, tc.body), nil
			})}
			ok, err := checkOpenAIServerStatus(client)
			if err != nil || ok != tc.want {
				t.Fatalf("checkOpenAIServerStatus() = (%v, %v), want (%v, nil)", ok, err, tc.want)
			}
		})
	}
}

func TestCheckIPRiskParsesScoreFromAPIBlock(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `<div>IP Fraud Risk API</div><pre>{"ip":"192.0.2.1","score":"36","risk":"low"}</pre>`
		return mockResponse(req, http.StatusOK, body), nil
	})}
	score, err := CheckIPRisk(client, "192.0.2.1", "", "")
	if err != nil || score != "36%" {
		t.Fatalf("CheckIPRisk() = (%q, %v), want (36%%, nil)", score, err)
	}
}

func TestCheckIPRiskMalformedPageReturnsErrorWithoutPanic(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `<div>IP Fraud Risk API</div><pre>{"risk":"low"}</pre>`), nil
	})}
	score, err := CheckIPRisk(client, "192.0.2.1", "", "")
	if err == nil || score != "" {
		t.Fatalf("CheckIPRisk() = (%q, %v), want an error for a missing score", score, err)
	}
}

func TestCheckIPRiskPrefersIPQualityScore(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if !strings.Contains(req.URL.Host, "ipqualityscore.com") || !strings.Contains(req.URL.Path, "/test-key/192.0.2.1") {
			t.Fatalf("unexpected IPQualityScore request: %s", req.URL)
		}
		return mockResponse(req, http.StatusOK, `{"success":true,"fraud_score":27}`), nil
	})}
	score, err := CheckIPRisk(client, "192.0.2.1", "test-key", "abuse-key")
	if err != nil || score != "27%" {
		t.Fatalf("CheckIPRisk() = (%q, %v), want (27%%, nil)", score, err)
	}
}

func TestCheckIPRiskUsesAbuseIPDBWhenIPQualityScoreUnavailable(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Host, "ipqualityscore.com") {
			return mockResponse(req, http.StatusServiceUnavailable, `temporarily unavailable`), nil
		}
		if req.URL.Host != "api.abuseipdb.com" || req.Header.Get("Key") != "abuse-key" {
			t.Fatalf("unexpected AbuseIPDB request: %s", req.URL)
		}
		return mockResponse(req, http.StatusOK, `{"data":{"abuseConfidenceScore":64}}`), nil
	})}
	score, err := CheckIPRisk(client, "192.0.2.1", "ipqs-key", "abuse-key")
	if err != nil || score != "64%" {
		t.Fatalf("CheckIPRisk() = (%q, %v), want (64%%, nil)", score, err)
	}
}

func TestCheckIPRiskFallsBackToScamalytics(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Host, "ipqualityscore.com") || req.URL.Host == "api.abuseipdb.com" {
			return mockResponse(req, http.StatusServiceUnavailable, `temporarily unavailable`), nil
		}
		if req.URL.Host != "scamalytics.com" {
			t.Fatalf("unexpected fallback request: %s", req.URL)
		}
		return mockResponse(req, http.StatusOK, `<div>IP Fraud Risk API</div><pre>{"score":"36"}</pre>`), nil
	})}
	score, err := CheckIPRisk(client, "192.0.2.1", "ipqs-key", "abuse-key")
	if err != nil || score != "36%" {
		t.Fatalf("CheckIPRisk() = (%q, %v), want Scamalytics fallback (36%%, nil)", score, err)
	}
}

func TestCheckTikTok(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `{"region":"us"}`), nil
	})}

	region, err := CheckTikTok(client)
	if err != nil {
		t.Fatalf("CheckTikTok() error = %v", err)
	}
	if region != "US" {
		t.Fatalf("region = %q, want US", region)
	}
}

func TestTikTokMissingRegionRemainsUnknown(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `<html><title>TikTok</title></html>`), nil
	})}
	region, err := CheckTikTok(client)
	if err != nil || region != "" {
		t.Fatalf("CheckTikTok() = (%q, %v), want Unknown", region, err)
	}
}

func TestCheckOpenAIRegionUsesChatGPTCloudflareTrace(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "chatgpt.com" || req.URL.Path != "/cdn-cgi/trace" {
			t.Fatalf("unexpected OpenAI trace URL: %s", req.URL)
		}
		return mockResponse(req, http.StatusOK, "fl=abc\nloc=JP\nip=192.0.2.1\n"), nil
	})}
	region, err := CheckOpenAIRegion(client)
	if err != nil || region != "JP" {
		t.Fatalf("CheckOpenAIRegion() = (%q, %v), want JP", region, err)
	}
}

func TestCheckClaudeUsesBlocklistAndMarksUnlistedRegions(t *testing.T) {
	for _, tc := range []struct {
		region            string
		available         bool
		regionUnconfirmed bool
	}{
		{region: "US", available: true},
		{region: "JP", available: true},
		{region: "HK", available: false},
		{region: "CN", available: false},
		{region: "AF", available: false},
		{region: "BY", available: false},
		{region: "CU", available: false},
		{region: "IR", available: false},
		{region: "KP", available: false},
		{region: "MO", available: false},
		{region: "RU", available: false},
		{region: "SY", available: false},
		{region: "XX", available: true, regionUnconfirmed: true},
	} {
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "claude.ai" || req.URL.Path != "/cdn-cgi/trace" {
				t.Fatalf("unexpected Claude trace URL: %s", req.URL)
			}
			return mockResponse(req, http.StatusOK, "loc="+tc.region+"\nip=192.0.2.1\n"), nil
		})}

		available, trace, err := CheckClaudeTrace(client)
		if err != nil {
			t.Fatalf("CheckClaudeTrace(%s) error = %v", tc.region, err)
		}
		if available != tc.available || trace.Region != tc.region || trace.RegionUnconfirmed != tc.regionUnconfirmed {
			t.Fatalf("CheckClaudeTrace(%s) = (%v, %+v), want available=%v / unconfirmed=%v", tc.region, available, trace, tc.available, tc.regionUnconfirmed)
		}
	}
}

func TestCheckClaudeLegacyInterfaceRetainsRegion(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, "loc=XX\nip=192.0.2.1\n"), nil
	})}
	available, region, err := CheckClaude(client)
	if err != nil || !available || region != "XX" {
		t.Fatalf("CheckClaude() = (%v, %q, %v), want (true, XX, nil)", available, region, err)
	}
}

func TestCheckGeminiParsesRegion(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `[1,null,null,123,4,"USA","en"]`
		return mockResponse(req, http.StatusOK, body), nil
	})}

	status, err := CheckGemini(client)
	if err != nil {
		t.Fatalf("CheckGemini() error = %v", err)
	}
	if status.Region != "US" || status.Access != AccessNormal {
		t.Fatalf("CheckGemini() = %+v, want US / AccessNormal", status)
	}
}

func TestRetryableHTTPError(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable} {
		err := retryableHTTPError("test", status)
		var retryErr *RetryableHTTPError
		if !errors.As(err, &retryErr) {
			t.Fatalf("retryableHTTPError(%d) = %T, want *RetryableHTTPError", status, err)
		}
	}
	if err := retryableHTTPError("test", http.StatusForbidden); err == nil {
		t.Fatal("HTTP 403 should not be retryable")
	}
}

func TestCheckGeminiDetectsSorryRedirect(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := mockResponse(req, http.StatusFound, "")
		resp.Header.Set("Location", "https://gemini.google.com/sorry/index")
		return resp, nil
	})}

	_, err := CheckGemini(client)
	if !errors.Is(err, ErrGeminiBotDetected) {
		t.Fatalf("CheckGemini() error = %v, want ErrGeminiBotDetected", err)
	}
}

func TestGetGoogleCountryPrefersVcenbf(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "policies.google.com" || req.Header.Get("Cookie") != "" {
			t.Fatalf("unexpected Google policy request: %s, Cookie=%q", req.URL, req.Header.Get("Cookie"))
		}
		return mockResponse(req, http.StatusOK, `<script>window.WIZ_global_data={"Vcenbf":"FI"};</script>`), nil
	})}
	region, err := GetGoogleCountry(client)
	if err != nil || region != "FI" {
		t.Fatalf("GetGoogleCountry() = (%q, %v), want FI", region, err)
	}
}

func TestGetGoogleCountryKeepsLegacyAlpha3Fallback(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `2,1,200,"JPN",null`), nil
	})}
	region, err := GetGoogleCountry(client)
	if err != nil || region != "JP" {
		t.Fatalf("GetGoogleCountry() = (%q, %v), want JP", region, err)
	}
}

func TestCheckGeminiByCountryMarksPolicyFallbackAsUncertain(t *testing.T) {
	for _, region := range []string{"US", "HK", "MO"} {
		status := CheckGeminiByCountry(region)
		if status.Region != region || status.Access != AccessRegionOnly {
			t.Fatalf("CheckGeminiByCountry(%s) = %+v, want AccessRegionOnly", region, status)
		}
	}
	if status := CheckGeminiByCountry("CN"); status.Access != AccessBlocked {
		t.Fatalf("CheckGeminiByCountry(CN) = %+v, want AccessBlocked", status)
	}
}

func TestCheckMuseAIRecognizesAYMChallenge(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "muse.ai" {
			t.Fatalf("unexpected unrelated request: %s", req.URL)
		}
		finalReq := req.Clone(context.Background())
		finalReq.URL = &url.URL{Scheme: "https", Host: "auth.muse.ai", Path: "/"}
		resp := mockResponse(req, http.StatusOK, `<!doctype html><title>Sign in</title>`)
		resp.Request = finalReq
		return resp, nil
	})}

	status, region, err := CheckMuseAI(client)
	if err != nil {
		t.Fatalf("CheckMuseAI() error = %v", err)
	}
	if status != "Risky" || region != "" {
		t.Fatalf("CheckMuseAI() = (%q, %q), want (Risky, empty region)", status, region)
	}
}

func TestCheckSpotifyReturnsMarketRegion(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `{"countryCode":"JP"}`), nil
	})}

	ok, region, err := CheckSpotify(client)
	if err != nil {
		t.Fatalf("CheckSpotify() error = %v", err)
	}
	if !ok || region != "JP" {
		t.Fatalf("CheckSpotify() = (%v, %q), want (true, JP)", ok, region)
	}
}

func TestCheckXUsesHomepageInsteadOfRobots(t *testing.T) {
	var requested []string
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requested = append(requested, req.URL.Path)
		if req.URL.Host != "x.com" || req.URL.Path != "/" {
			t.Fatalf("unexpected X endpoint: %s", req.URL)
		}
		body := `<html><head><meta name="twitter-site-verification" content="token"><script src="https://abs.twimg.com/x-web/x-web/entry-client-test.js"></script></head><body></body></html>`
		return mockResponse(req, http.StatusOK, body), nil
	})}
	ok, err := CheckX(client)
	if err != nil || !ok || len(requested) != 1 || requested[0] != "/" {
		t.Fatalf("CheckX() = (%v, %v), requests=%v; want homepage-only success", ok, err, requested)
	}
}

func TestCheckXRejectsIPv6AddressOnlyFallbackPage(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `<html><body>2001:db8::1234</body></html>`), nil
	})}
	ok, err := CheckX(client)
	if err != nil || ok {
		t.Fatalf("CheckX() = (%v, %v), want Unknown for an IPv6-address-only page", ok, err)
	}
}

func TestCheckXRejectsPlainIPv6FallbackText(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "x.com" || req.URL.Path != "/" {
			t.Fatalf("unexpected X endpoint: %s", req.URL)
		}
		return mockResponse(req, http.StatusOK, "IPv6\n"), nil
	})}
	ok, err := CheckX(client)
	if err != nil || ok {
		t.Fatalf("CheckX() = (%v, %v), want false for plain IPv6 fallback", ok, err)
	}
}

func TestCheckXRejectsOffSiteRedirect(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "x.com" {
			t.Fatalf("off-site redirect must not be followed: %s", req.URL)
		}
		resp := mockResponse(req, http.StatusMovedPermanently, "", nil)
		resp.Header.Set("Location", "https://example.org/")
		return resp, nil
	})}
	ok, err := CheckX(client)
	if err != nil || ok {
		t.Fatalf("CheckX() = (%v, %v), want false for off-site redirect", ok, err)
	}
}

func TestCheckXRejectsCloudflareChallenge(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := mockResponse(req, http.StatusOK, `<html><title>Just a moment...</title><div id="cf-challenge-running"></div></html>`)
		resp.Header.Set("CF-Mitigated", "challenge")
		resp.Header.Set("Server", "cloudflare")
		return resp, nil
	})}
	ok, err := CheckX(client)
	if err != nil || ok {
		t.Fatalf("CheckX() = (%v, %v), want Unknown on Cloudflare challenge", ok, err)
	}
}

func TestCheckXGeneric403RemainsUnknown(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusForbidden, `Access denied`), nil
	})}
	ok, err := CheckX(client)
	if err != nil || ok {
		t.Fatalf("CheckX() = (%v, %v), want Unknown for generic 403", ok, err)
	}
}

func TestCheckXHomepage429RemainsRetryableUnknown(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusTooManyRequests, "rate limited"), nil
	})}
	ok, err := CheckX(client)
	var retryErr *RetryableHTTPError
	if ok || !errors.As(err, &retryErr) {
		t.Fatalf("CheckX() = (%v, %v), want retryable Unknown", ok, err)
	}
}

func TestCheckCopilotCloudflareAPIBlockFallsBackToHomepage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		homeStatus int
		wantHome   bool
	}{
		{name: "homepage reachable", homeStatus: http.StatusOK, wantHome: true},
		{name: "homepage blocked", homeStatus: http.StatusForbidden, wantHome: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/c/api/user" {
					resp := mockResponse(req, http.StatusForbidden, `<title>Attention Required! | Cloudflare</title><h1>Sorry, you have been blocked</h1>`)
					resp.Header.Set("Server", "cloudflare")
					return resp, nil
				}
				return mockResponse(req, tc.homeStatus, `<html><title>Copilot</title></html>`), nil
			})}
			homeOK, apiOK, err := CheckCopilot(client)
			if err != nil || homeOK != tc.wantHome || apiOK {
				t.Fatalf("CheckCopilot() = (%v, %v, %v), want (%v, false, nil)", homeOK, apiOK, err, tc.wantHome)
			}
		})
	}
}

func TestCheckCopilotFallsBackWhenProxyReturns403ErrorForUserAPI(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/c/api/user" {
			return nil, errors.New("can not connect remote err code: 403")
		}
		return mockResponse(req, http.StatusOK, `<html><title>Copilot</title></html>`), nil
	})}
	homeOK, apiOK, err := CheckCopilot(client)
	if err != nil || !homeOK || apiOK {
		t.Fatalf("CheckCopilot() = (%v, %v, %v), want (true, false, nil)", homeOK, apiOK, err)
	}
}

func TestCheckCopilotAcceptsValidUserJSON(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `{"id":"user-1","regionCode":"JP"}`), nil
	})}
	homeOK, apiOK, err := CheckCopilot(client)
	if err != nil || !homeOK || !apiOK {
		t.Fatalf("CheckCopilot() = (%v, %v, %v), want (true, true, nil)", homeOK, apiOK, err)
	}
}

func TestGeminiZeroValueIsUnknown(t *testing.T) {
	if (GeminiStatus{}).Access == AccessNormal {
		t.Fatal("zero-value GeminiStatus must not be treated as a successful unlock")
	}
}

func TestCheckSpotifyDoesNotInferRegionFromLocalized404HTML(t *testing.T) {
	var playerRequested bool
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "www.spotify.com":
			resp := mockResponse(req, http.StatusOK, `<html><title>找不到頁面 - Spotify</title><h1>404</h1></html>`)
			finalReq := req.Clone(context.Background())
			finalReq.URL, _ = url.Parse("https://www.spotify.com/hk-zh/api/content/v1/country-selector/")
			resp.Request = finalReq
			return resp, nil
		case "open.spotify.com":
			playerRequested = true
			return mockResponse(req, http.StatusOK, `<html><title>Spotify - Web Player</title></html>`), nil
		default:
			t.Fatalf("unexpected Spotify host: %s", req.URL.Host)
			return nil, errors.New("unexpected host")
		}
	})}

	ok, region, err := CheckSpotify(client)
	if err != nil || !ok || region != "" || !playerRequested {
		t.Fatalf("CheckSpotify() = (%v, %q, %v), playerRequested=%v; want player homepage success without inferred region", ok, region, err, playerRequested)
	}
}

func TestCheckSpotifyUsesValidJSONCountryCode(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusOK, `{"countryCode":"JP"}`), nil
	})}
	ok, region, err := CheckSpotify(client)
	if err != nil || !ok || region != "JP" {
		t.Fatalf("CheckSpotify() = (%v, %q, %v), want true / JP", ok, region, err)
	}
}

func TestCheckSpotifyDoesNotAddTagWhenBothAPIAndPlayerAreBlocked(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "www.spotify.com":
			return mockResponse(req, http.StatusForbidden, `Access denied`), nil
		case "open.spotify.com":
			return mockResponse(req, http.StatusForbidden, `Access denied`), nil
		default:
			t.Fatalf("unexpected Spotify host: %s", req.URL.Host)
			return nil, errors.New("unexpected host")
		}
	})}
	ok, region, err := CheckSpotify(client)
	if err == nil || ok || region != "" {
		t.Fatalf("CheckSpotify() = (%v, %q, %v), want no unlock and an unknown error", ok, region, err)
	}
}

func TestSpotify403RemainsUnknown(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusForbidden, ""), nil
	})}
	ok, region, err := CheckSpotify(client)
	if err == nil || ok || region != "" {
		t.Fatalf("CheckSpotify() = (%v, %q, %v), want unknown error", ok, region, err)
	}
}

func TestTikTok403RemainsUnknown(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusForbidden, ""), nil
	})}
	region, err := CheckTikTok(client)
	if err == nil || region != "" {
		t.Fatalf("CheckTikTok() = (%q, %v), want unknown error", region, err)
	}
}

func TestCheckCopilotHTTP429FallsBackToReachableHomepage(t *testing.T) {
	var homeRequested bool
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/c/api/user" {
			return mockResponse(req, http.StatusTooManyRequests, "rate limited"), nil
		}
		if req.URL.Path == "/" {
			homeRequested = true
			return mockResponse(req, http.StatusOK, `<html><title>Copilot</title></html>`), nil
		}
		t.Fatalf("unexpected Copilot endpoint: %s", req.URL)
		return nil, errors.New("unexpected endpoint")
	})}
	homeOK, apiOK, err := CheckCopilot(client)
	if err != nil || !homeOK || apiOK || !homeRequested {
		t.Fatalf("CheckCopilot() = (%v, %v, %v), homepage requested=%v; want (true, false, nil, true)", homeOK, apiOK, err, homeRequested)
	}
}

func TestCheckCopilotHTTP429AndHomepage429RemainRetryableUnknown(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusTooManyRequests, "rate limited"), nil
	})}
	_, _, err := CheckCopilot(client)
	var retryErr *RetryableHTTPError
	if !errors.As(err, &retryErr) {
		t.Fatalf("CheckCopilot() error = %v, want retryable Unknown", err)
	}
}

func TestCheckSpotifyHTTP429FallsBackToReachableWebPlayer(t *testing.T) {
	var playerRequested bool
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "www.spotify.com" {
			return mockResponse(req, http.StatusTooManyRequests, "rate limited"), nil
		}
		if req.URL.Host == "open.spotify.com" {
			playerRequested = true
			return mockResponse(req, http.StatusOK, `<html><title>Spotify Web Player</title></html>`), nil
		}
		t.Fatalf("unexpected Spotify endpoint: %s", req.URL)
		return nil, errors.New("unexpected endpoint")
	})}
	ok, region, err := CheckSpotify(client)
	if err != nil || !ok || region != "" || !playerRequested {
		t.Fatalf("CheckSpotify() = (%v, %q, %v), player requested=%v; want player fallback success without inferred region", ok, region, err, playerRequested)
	}
}

func TestCheckSpotifyHTTP429AndPlayer403RemainUnknown(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "www.spotify.com" {
			return mockResponse(req, http.StatusTooManyRequests, "rate limited"), nil
		}
		return mockResponse(req, http.StatusForbidden, "Access denied"), nil
	})}
	ok, region, err := CheckSpotify(client)
	if err == nil || ok || region != "" {
		t.Fatalf("CheckSpotify() = (%v, %q, %v), want Unknown without SP", ok, region, err)
	}
}

func TestMuseAccessibleHomepageReturnsYes(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "muse.ai" {
			t.Fatalf("unexpected Muse host: %s", req.URL.Host)
		}
		return mockResponse(req, http.StatusOK, `<html><title>Muse AI</title><main>Welcome</main></html>`), nil
	})}
	status, _, err := CheckMuseAI(client)
	if err != nil || status != "Yes" {
		t.Fatalf("CheckMuseAI() = (%q, %v), want (Yes, nil)", status, err)
	}
}

func TestMuseGeneric403RemainsUnknown(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusForbidden, "Access denied"), nil
	})}
	status, region, err := CheckMuseAI(client)
	if err == nil || status != "" || region != "" {
		t.Fatalf("CheckMuseAI() = (%q, %q, %v), want Unknown", status, region, err)
	}
}

func TestMuseExplicitRegionDenialDoesNotUnlock(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return mockResponse(req, http.StatusForbidden, "This service is not available in your country"), nil
	})}
	status, _, err := CheckMuseAI(client)
	if err != nil || status != "No" {
		t.Fatalf("CheckMuseAI() = (%q, %v), want explicit region denial", status, err)
	}
}

func TestCheckCopilotProxy429ErrorFallsBackToHomepage(t *testing.T) {
	var homeRequested bool
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/c/api/user" {
			return nil, errors.New("can not connect remote err code: 429")
		}
		if req.URL.Path == "/" {
			homeRequested = true
			return mockResponse(req, http.StatusOK, `<html><title>Copilot</title></html>`), nil
		}
		t.Fatalf("unexpected Copilot endpoint: %s", req.URL)
		return nil, errors.New("unexpected endpoint")
	})}
	homeOK, apiOK, err := CheckCopilot(client)
	if err != nil || !homeOK || apiOK || !homeRequested {
		t.Fatalf("CheckCopilot() = (%v, %v, %v), homepage requested=%v; want (true, false, nil, true)", homeOK, apiOK, err, homeRequested)
	}
}

func TestCheckSpotifyProxy429ErrorFallsBackToWebPlayer(t *testing.T) {
	var playerRequested bool
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "www.spotify.com" {
			return nil, errors.New("can not connect remote err code: 429")
		}
		if req.URL.Host == "open.spotify.com" {
			playerRequested = true
			return mockResponse(req, http.StatusOK, `<html><title>Spotify Web Player</title></html>`), nil
		}
		t.Fatalf("unexpected Spotify endpoint: %s", req.URL)
		return nil, errors.New("unexpected endpoint")
	})}
	ok, region, err := CheckSpotify(client)
	if err != nil || !ok || region != "" || !playerRequested {
		t.Fatalf("CheckSpotify() = (%v, %q, %v), player requested=%v; want player fallback success without inferred region", ok, region, err, playerRequested)
	}
}

func TestGetGoogleCountryUsesAnonymousRequestWithoutCookieJar(t *testing.T) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	policyURL, _ := url.Parse("https://policies.google.com/terms?hl=en-US")
	jar.SetCookies(policyURL, []*http.Cookie{{Name: "SID", Value: "account-session"}})

	client := &http.Client{
		Jar: jar,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("Cookie") != "" {
				t.Fatalf("Google policy fallback sent cookies: %q", req.Header.Get("Cookie"))
			}
			return mockResponse(req, http.StatusOK, `<script>window.WIZ_global_data={"Vcenbf":"US"};</script>`), nil
		}),
	}

	region, err := GetGoogleCountry(client)
	if err != nil || region != "US" {
		t.Fatalf("GetGoogleCountry() = (%q, %v), want (US, nil)", region, err)
	}
}

func TestCheckCopilotDetailedReturnsRegionOnlyFromValidUserAPI(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/c/api/user" {
			t.Fatalf("unexpected Copilot request: %s", req.URL)
		}
		return mockResponse(req, http.StatusOK, `{"id":"user-1","regionCode":"US"}`), nil
	})}
	result, err := CheckCopilotDetailed(client)
	if err != nil || !result.HomeOK || !result.APIOK || result.Region != "US" {
		t.Fatalf("CheckCopilotDetailed() = (%+v, %v), want home/API success with US", result, err)
	}
}

func TestCheckCopilotHomepageFallbackDoesNotInventRegion(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/c/api/user" {
			return mockResponse(req, http.StatusTooManyRequests, `rate limited`), nil
		}
		return mockResponse(req, http.StatusOK, `<html><title>Copilot</title></html>`), nil
	})}
	result, err := CheckCopilotDetailed(client)
	if err != nil || !result.HomeOK || result.APIOK || result.Region != "" {
		t.Fatalf("CheckCopilotDetailed() = (%+v, %v), want homepage-only with no region", result, err)
	}
}

func TestNetflixDetailedExtractsRegionFromLocalizedTitleURL(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := mockResponse(req, http.StatusOK, `<title>LEGO Ninjago</title>`)
		finalReq := req.Clone(context.Background())
		finalReq.URL, _ = url.Parse("https://www.netflix.com/gb/title/81280792")
		resp.Request = finalReq
		return resp, nil
	})}
	result, err := CheckNetflixDetailed(client)
	if err != nil || !result.RegionalCatalog || result.Region != "GB" {
		t.Fatalf("CheckNetflixDetailed() = (%+v, %v), want regional title access in GB", result, err)
	}
}

func TestCheckXCloudflareRegionUsesXTrace(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "x.com" || req.URL.Path != "/cdn-cgi/trace" {
			t.Fatalf("unexpected X trace URL: %s", req.URL)
		}
		return mockResponse(req, http.StatusOK, "fl=abc\nloc=CA\nip=192.0.2.1\n"), nil
	})}
	region, err := CheckXCloudflareRegion(client)
	if err != nil || region != "CA" {
		t.Fatalf("CheckXCloudflareRegion() = (%q, %v), want CA", region, err)
	}
}
