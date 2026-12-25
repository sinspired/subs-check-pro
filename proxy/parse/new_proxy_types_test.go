package parse

import "testing"

func TestParseMihomoNewProxyTypes(t *testing.T) {
	const config = `
proxies:
  - name: naive
    type: naive
    server: proxy.example.com
    port: 443
    username: username
    password: password
    protocol: https
    udp: true
    udp-over-tcp: true
    udp-over-tcp-version: 1
    sni: proxy.example.com
    ech-opts:
      enable: true
      config: "dGVzdA=="
      query-server-name: ech.example.com
    idle-timeout: 600
    tunnel-timeout: 1800
    insecure-concurrency: 2
    extra-headers: "X-Example: value\r\n"
    ip-version: dual
  - name: shadowquic
    type: shadowquic
    server: www.example.com
    port: 10443
    username: username
    password: password
    sni: example.com
    alpn: [h3]
    quic-versions: [v1]
    udp-over-stream: false
    zero-rtt: false
    keep-alive-interval: 10000
    congestion-controller: cubic
    up: 100 Mbps
    down: 100 Mbps
    cwnd: 32
    bbr-profile: standard
    max-datagram-frame-size: 1400
    max-open-streams: 1024
    recv-window-conn: 0
    recv-window: 0
    disable-mtu-discovery: false
  - name: easytier
    type: easytier
    network-name: example
    network-secret: secret
    peers:
      - tcp://192.0.2.10:11010
      - udp://192.0.2.11:11010
    secure-mode: true
    local-private-key: base64-private-key
    local-public-key: base64-public-key
    listeners: ["tcp://0.0.0.0:11010"]
    no-listener: true
    exit-nodes: ["10.144.0.1"]
    proxy-networks: ["10.0.0.0/24"]
    udp: true
    enable-encryption: true
    encryption-algorithm: aes-gcm
    mtu: 1380
    ip-version: ipv4-prefer
  - name: zerotier
    type: zerotier
    network: "0123456789abcdef"
    state-dir: ./zerotier-node
    identity-secret: "0123456789:0:public-key:private-key"
    planet: ./planet
    mtu: 1400
    physical-mtu: 1432
    ip-stack:
      mode: auto
      congestion-controller: cubic
    primary-port: 0
    secondary-port: 0
    tcp-fallback-mode: auto
    tcp-fallback-relay: 204.80.128.1:443
    remote-trace-target: "0123456789"
    remote-trace-level: 0
    low-bandwidth: false
    encrypted-hello: false
    orbit:
      - world: "0123456789abcdef"
        seed: "0123456789"
    udp: true
    remote-dns-resolve: true
    dns: [10.147.17.1]
    ip-version: ipv4-prefer
`
	nodes, err := ParseSubscriptionData([]byte(config), "mihomo-new-proxies.yaml")
	if err != nil {
		t.Fatalf("ParseSubscriptionData returned error: %v", err)
	}
	if len(nodes) != 4 {
		t.Fatalf("got %d nodes, want 4", len(nodes))
	}

	for i, wantType := range []string{"naive", "shadowquic", "easytier", "zerotier"} {
		if got := nodes[i]["type"]; got != wantType {
			t.Errorf("node %d type = %v, want %s", i, got, wantType)
		}
	}

	if nodes[0]["udp-over-tcp"] != true || nodes[0]["udp-over-tcp-version"] == nil {
		t.Errorf("Naive fields were not preserved: %#v", nodes[0])
	}
	if nodes[0]["ech-opts"] == nil || nodes[0]["extra-headers"] == nil {
		t.Errorf("Naive nested / string fields were not preserved: %#v", nodes[0])
	}
	if nodes[1]["quic-versions"] == nil || nodes[1]["max-open-streams"] == nil {
		t.Errorf("ShadowQUIC fields were not preserved: %#v", nodes[1])
	}
	if nodes[2]["network-name"] != "example" || nodes[2]["peers"] == nil {
		t.Errorf("EasyTier fields were not preserved: %#v", nodes[2])
	}
	if nodes[3]["network"] != "0123456789abcdef" || nodes[3]["ip-stack"] == nil || nodes[3]["orbit"] == nil {
		t.Errorf("ZeroTier fields were not preserved: %#v", nodes[3])
	}
}

func TestNormalizeOverlayProxyRequiredFields(t *testing.T) {
	cases := []struct {
		name string
		node map[string]any
		want bool
	}{
		{
			name: "easytier without network-name",
			node: map[string]any{"name": "et", "type": "easytier"},
			want: false,
		},
		{
			name: "easytier with network-name",
			node: map[string]any{"name": "et", "type": "easytier", "network-name": "example"},
			want: true,
		},
		{
			name: "zerotier without network",
			node: map[string]any{"name": "zt", "type": "zerotier"},
			want: false,
		},
		{
			name: "zerotier with network",
			node: map[string]any{"name": "zt", "type": "zerotier", "network": "0123456789abcdef"},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeNode(tc.node); got != tc.want {
				t.Fatalf("NormalizeNode() = %v, want %v", got, tc.want)
			}
		})
	}
}
