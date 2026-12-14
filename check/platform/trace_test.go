package platform

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type traceRoundTripFunc func(*http.Request) (*http.Response, error)

func (f traceRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestOpenAITraceReturnsRegionAndIP(t *testing.T) {
	client := &http.Client{Transport: traceRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "ios.chat.openai.com" || req.URL.Path != "/cdn-cgi/trace" {
			t.Fatalf("unexpected trace URL: %s", req.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("loc=JP\nip=8.8.8.8\ncolo=NRT\n")),
			Request:    req,
		}, nil
	})}
	trace, err := CheckOpenAITrace(client)
	if err != nil || trace.Region != "JP" || trace.IP != "8.8.8.8" {
		t.Fatalf("CheckOpenAITrace() = (%+v, %v), want JP / 8.8.8.8 from the iOS ChatGPT host", trace, err)
	}
}

func TestClaudeTraceReturnsRegionAndIP(t *testing.T) {
	client := &http.Client{Transport: traceRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "claude.ai" || req.URL.Path != "/cdn-cgi/trace" {
			t.Fatalf("unexpected trace URL: %s", req.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("loc=CA\nip=1.1.1.1\n")),
			Request:    req,
		}, nil
	})}
	_, trace, err := CheckClaudeTrace(client)
	if err != nil || trace.Region != "CA" || trace.IP != "1.1.1.1" {
		t.Fatalf("CheckClaudeTrace() = (%+v, %v), want CA / 1.1.1.1", trace, err)
	}
}

func TestTraceRegionCanRemainUsefulWhenIPFieldIsInvalid(t *testing.T) {
	client := &http.Client{Transport: traceRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("loc=US\nip=not-an-ip\n")),
			Request:    req,
		}, nil
	})}
	trace, err := CheckOpenAITrace(client)
	if err != nil || trace.Region != "US" || trace.IP != "" {
		t.Fatalf("CheckOpenAITrace() = (%+v, %v), want valid region and empty invalid IP from the iOS ChatGPT host", trace, err)
	}
}
