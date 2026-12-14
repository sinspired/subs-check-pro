package proxies

import (
	"strings"
	"testing"

	"github.com/sinspired/subs-check-pro/v3/config"
)

func TestShouldResolveLocalISPOnlyWhenAPIKeyIsConfigured(t *testing.T) {
	oldCheck := config.GlobalConfig.ISPCheck
	oldIPAPI := config.GlobalConfig.ISPCheckAPIKeyIPAPI
	oldProxyCheck := config.GlobalConfig.ISPCheckAPIKeyProxyCheck
	oldIPLocate := config.GlobalConfig.ISPCheckAPIKeyIPLocate
	oldIPData := config.GlobalConfig.ISPCheckAPIKeyIPData
	t.Cleanup(func() {
		config.GlobalConfig.ISPCheck = oldCheck
		config.GlobalConfig.ISPCheckAPIKeyIPAPI = oldIPAPI
		config.GlobalConfig.ISPCheckAPIKeyProxyCheck = oldProxyCheck
		config.GlobalConfig.ISPCheckAPIKeyIPLocate = oldIPLocate
		config.GlobalConfig.ISPCheckAPIKeyIPData = oldIPData
	})

	config.GlobalConfig.ISPCheck = true
	config.GlobalConfig.ISPCheckAPIKeyIPAPI = ""
	config.GlobalConfig.ISPCheckAPIKeyProxyCheck = ""
	config.GlobalConfig.ISPCheckAPIKeyIPLocate = ""
	config.GlobalConfig.ISPCheckAPIKeyIPData = ""
	if shouldResolveLocalISP("Local ISP") {
		t.Fatal("Local ISP should not trigger an ISP API call without an API key")
	}

	config.GlobalConfig.ISPCheckAPIKeyIPLocate = "test-key"
	if !shouldResolveLocalISP("Local ISP") {
		t.Fatal("Local ISP should be resolved by the configured ISP API key")
	}
	if shouldResolveLocalISP("US¹") {
		t.Fatal("a resolved country tag must not trigger the Local ISP fallback")
	}

	config.GlobalConfig.ISPCheck = false
	if shouldResolveLocalISP("Local ISP") {
		t.Fatal("disabled ISP checks must not trigger the fallback")
	}
}

func TestGetProxyCountryFromTraceIPRejectsPrivateOrInvalidIP(t *testing.T) {
	for _, ip := range []string{"not-an-ip", "10.0.0.1", "192.168.1.1", "127.0.0.1", "fe80::1"} {
		_, _, _, _, _, err := GetProxyCountryFromTraceIP(nil, nil, ip, "US", "chatgpt")
		if err == nil {
			t.Errorf("GetProxyCountryFromTraceIP(%q) error = nil, want invalid/private IP rejection", ip)
		}
	}
}

func TestIPAPIPoolExcludesDisqualifiedEndpoints(t *testing.T) {
	for _, endpoint := range ipAPIs {
		if strings.Contains(endpoint, "r.inews.qq.com") {
			t.Fatalf("r.inews.qq.com should be removed after repeated dual-Trace IP mismatches")
		}
		if strings.Contains(endpoint, "qifu-api.baidubce.com") {
			t.Fatalf("qifu-api.baidubce.com should be removed after repeated attempts with zero selections")
		}
	}
}
