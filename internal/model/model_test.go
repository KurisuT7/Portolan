package model

import "testing"

func TestRealityTargetSafetyRules(t *testing.T) {
	valid := RealitySpec{
		UUID: "uuid", PrivateKey: "private", PublicKey: "public",
		Flow: "xtls-rprx-vision", HandshakeServer: "aws.amazon.com", HandshakePort: 443,
		ServerName: "aws.amazon.com", Fingerprint: "chrome", ShortIDs: []string{"aabbccdd"}, Transport: "tcp",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("validated Reality target rejected: %v", err)
	}

	mismatch := valid
	mismatch.ServerName = "www.amazon.com"
	if err := mismatch.Validate(); err == nil {
		t.Fatal("mismatched Reality handshake target and SNI were accepted")
	}

	cloudflare := valid
	cloudflare.HandshakeServer = "www.cloudflare.com"
	cloudflare.ServerName = "www.cloudflare.com"
	if err := cloudflare.Validate(); err == nil {
		t.Fatal("Cloudflare Reality target was accepted")
	}
}

func TestRealityTransportSettingsAllowlist(t *testing.T) {
	t.Parallel()
	base := RealitySpec{
		UUID: "uuid", PrivateKey: "private", PublicKey: "public",
		HandshakeServer: "aws.amazon.com", HandshakePort: 443,
		ServerName: "aws.amazon.com", Fingerprint: "chrome", ShortIDs: []string{"aabbccdd"},
	}

	allowedCases := []struct {
		transport string
		settings  map[string]string
	}{
		{transport: "", settings: nil},
		{transport: "tcp", settings: map[string]string{}},
		{transport: "http", settings: map[string]string{"path": "/edge", "host": "front.example.com"}},
		{transport: "ws", settings: map[string]string{"path": "/ws", "host": "ws.example.com"}},
		{transport: "httpupgrade", settings: map[string]string{"path": "/up", "host": "up.example.com"}},
		{transport: "grpc", settings: map[string]string{"service_name": "edge"}},
	}
	for _, tc := range allowedCases {
		spec := base
		spec.Transport = tc.transport
		spec.TransportSettings = tc.settings
		if err := spec.Validate(); err != nil {
			t.Errorf("transport %q with %v rejected: %v", tc.transport, tc.settings, err)
		}
	}

	rejectedCases := []struct {
		transport string
		key       string
	}{
		{"tcp", "path"},
		{"tcp", "host"},
		{"tcp", "service_name"},
		{"grpc", "path"},
		{"grpc", "host"},
		{"http", "service_name"},
		{"ws", "service_name"},
		{"httpupgrade", "service_name"},
		{"tcp", "security"},
		{"grpc", "security"},
		{"grpc", "encryption"},
		{"grpc", "sni"},
		{"grpc", "fp"},
		{"grpc", "pbk"},
		{"grpc", "sid"},
		{"grpc", "type"},
		{"grpc", "flow"},
		{"ws", "alpn"},
	}
	for _, tc := range rejectedCases {
		spec := base
		spec.Transport = tc.transport
		spec.TransportSettings = map[string]string{tc.key: "injected"}
		if err := spec.Validate(); err == nil {
			t.Errorf("transport %q accepted disallowed setting %q", tc.transport, tc.key)
		}
	}
}

func TestForwardNormalizesIPv4AndIPv6Targets(t *testing.T) {
	t.Parallel()
	for _, target := range []struct {
		input string
		want  string
	}{
		{input: "203.0.113.8", want: "203.0.113.8"},
		{input: "2001:0db8::8", want: "2001:db8::8"},
		{input: "[2001:db8::8]", want: "2001:db8::8"},
		{input: "relay.example.com", want: "relay.example.com"},
	} {
		target := target
		t.Run(target.input, func(t *testing.T) {
			forward := Forward{
				IngressServerID: "entry", Name: "port target", ListenPort: 2443,
				Networks: []string{"tcp"}, TargetHost: target.input, TargetPort: 443,
				Engine: ForwardSingBox, Enabled: true,
			}
			if err := forward.Validate(); err != nil {
				t.Fatalf("valid target %q rejected: %v", target.input, err)
			}
			if got := NormalizeHost(target.input); got != target.want {
				t.Fatalf("NormalizeHost(%q) = %q, want %q", target.input, got, target.want)
			}
		})
	}
}

func TestForwardRejectsDirectSelfLoop(t *testing.T) {
	t.Parallel()
	forward := Forward{
		IngressServerID: "same", TargetServerID: "same", Name: "loop",
		ListenPort: 2443, TargetHost: "203.0.113.8", TargetPort: 2443,
		Networks: []string{"tcp"}, Engine: ForwardRealm, Enabled: true,
	}
	if err := forward.Validate(); err == nil {
		t.Fatal("forward targeting its own listening port was accepted")
	}
}

func TestPublicRoutableIPRejectsSharedAndPrivateAddresses(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		address string
		want    bool
	}{
		{address: "100.88.13.252", want: false},
		{address: "100.64.0.1", want: false},
		{address: "100.127.255.254", want: false},
		{address: "10.0.0.1", want: false},
		{address: "203.0.113.8", want: true},
		{address: "2001:db8::8", want: true},
	} {
		if got := IsPublicRoutableIP(test.address); got != test.want {
			t.Errorf("IsPublicRoutableIP(%q) = %v, want %v", test.address, got, test.want)
		}
	}
}

func TestSelectServerTargetAddressSeparatesPublicIngressAndEgressFamilies(t *testing.T) {
	t.Parallel()
	dualEgress := Server{EgressIPv4: true, EgressIPv6: true}
	ipv4Egress := Server{EgressIPv4: true}
	ipv6Egress := Server{EgressIPv6: true}
	cgnatDualEgress := Server{
		Address: "2001:db8:100:dfd::", IPv6Address: "2001:db8:100:dfd::",
		EgressIPv4: true, EgressIPv6: true,
	}
	dualTarget := Server{
		Address: "203.0.113.20", IPv4Address: "203.0.113.20", IPv6Address: "2001:db8::20",
	}
	ipv6PublicIngressTarget := Server{
		Address: "100.88.13.252", IPv6Address: "2001:db8::30",
	}
	ipv4PublicIngressTarget := Server{
		Address: "203.0.113.31", IPv4Address: "203.0.113.31",
	}

	if got := SelectServerTargetAddress(dualEgress, ipv6PublicIngressTarget); got != "2001:db8::30" {
		t.Fatalf("dual-stack egress selected %q for IPv6-only public target", got)
	}
	if got := SelectServerTargetAddress(cgnatDualEgress, ipv4PublicIngressTarget); got != "203.0.113.31" {
		t.Fatalf("CGNAT server lost IPv4 egress and selected %q for IPv4 target", got)
	}
	if got := SelectServerTargetAddress(ipv4Egress, dualTarget); got != "203.0.113.20" {
		t.Fatalf("IPv4 egress selected %q for dual-stack target", got)
	}
	if got := SelectServerTargetAddress(ipv6Egress, dualTarget); got != "2001:db8::20" {
		t.Fatalf("IPv6 egress selected %q for dual-stack target", got)
	}
	if got := SelectServerTargetAddress(dualEgress, Server{
		Address: "2001:db8::21", IPv4Address: "203.0.113.21", IPv6Address: "2001:db8::21",
	}); got != "2001:db8::21" {
		t.Fatalf("configured IPv6 preference selected %q", got)
	}
	if got := SelectServerTargetAddress(dualEgress, Server{Address: "relay.example.com", IPv6Address: "2001:db8::40"}); got != "relay.example.com" {
		t.Fatalf("explicit hostname override selected %q", got)
	}
}

func TestShadowTLSValidationRejectsControlCharactersAndAllowsPrintablePunctuation(t *testing.T) {
	t.Parallel()
	valid := ShadowTLSSpec{
		Password:        `stls;host=example.com,p="a'b"\c`,
		HandshakeServer: "aws.amazon.com",
		HandshakePort:   443,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("printable punctuation in ShadowTLS password rejected: %v", err)
	}

	for _, tc := range []struct {
		name string
		spec ShadowTLSSpec
	}{
		{"password newline", ShadowTLSSpec{Password: "abc\ndef", HandshakeServer: "aws.amazon.com", HandshakePort: 443}},
		{"password carriage return", ShadowTLSSpec{Password: "abc\rdef", HandshakeServer: "aws.amazon.com", HandshakePort: 443}},
		{"password tab", ShadowTLSSpec{Password: "abc\tdef", HandshakeServer: "aws.amazon.com", HandshakePort: 443}},
		{"password nul", ShadowTLSSpec{Password: "abc\x00def", HandshakeServer: "aws.amazon.com", HandshakePort: 443}},
		{"password del", ShadowTLSSpec{Password: "abc\x7fdef", HandshakeServer: "aws.amazon.com", HandshakePort: 443}},
		{"handshake server newline", ShadowTLSSpec{Password: "secret", HandshakeServer: "aws.amazon.com\n", HandshakePort: 443}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.spec.Validate(); err == nil {
				t.Fatalf("ShadowTLS spec with control character accepted: %+v", tc.spec)
			}
		})
	}
}

func TestNodeValidationRejectsControlCharacters(t *testing.T) {
	t.Parallel()
	validSS := Node{
		Name: "东京节点 · 1", Protocol: ProtocolShadowsocks, ListenPort: 8388,
		SS: &SSSpec{Method: "aes-256-gcm", Password: "8JCsPssfgS8tiRwiMlhARg=="},
	}
	if err := validSS.Validate(); err != nil {
		t.Fatalf("valid Shadowsocks node rejected: %v", err)
	}
	validSnell := Node{
		Name: "已发现 Snell v5 · 6160", Protocol: ProtocolSnell, ListenPort: 6160,
		Snell: &SnellSpec{Version: 5, PSK: "0123456789abcdef"},
	}
	if err := validSnell.Validate(); err != nil {
		t.Fatalf("valid Snell node rejected: %v", err)
	}

	for _, bad := range []string{"a\nb", "a\rb", "a\tb", "a\x00b", "a\x7fb", "a\u2028b"} {
		ssName := validSS
		ssName.Name = bad
		if err := ssName.Validate(); err == nil {
			t.Errorf("node name %q accepted", bad)
		}

		ssPass := validSS
		ssPass.SS = &SSSpec{Method: "aes-256-gcm", Password: "secret" + bad}
		if err := ssPass.Validate(); err == nil {
			t.Errorf("Shadowsocks password %q accepted", bad)
		}

		snellPSK := validSnell
		snellPSK.Snell = &SnellSpec{Version: 5, PSK: "0123456789ab" + bad}
		if err := snellPSK.Validate(); err == nil {
			t.Errorf("Snell PSK %q accepted", bad)
		}
	}
}

func TestValidateExternalPermitsUnmanagedSettingsWithoutWeakeningManagedRules(t *testing.T) {
	t.Parallel()
	extReality := Node{
		Name: "已发现 · Reality", Protocol: ProtocolReality, ListenPort: 443,
		Reality: &RealitySpec{
			UUID:            "2f021724-15a1-4e7f-b98a-3e40b7016f26",
			HandshakeServer: "198.51.100.10", HandshakePort: 443, ServerName: "cdn.cloudflare.com",
			PrivateKey: "priv", PublicKey: "pub", Fingerprint: "chrome", Transport: "tcp",
		},
	}
	if err := extReality.ValidateExternal(); err != nil {
		t.Fatalf("ValidateExternal rejected valid unmanaged Reality node: %v", err)
	}
	if err := extReality.Validate(); err == nil {
		t.Fatal("managed Validate unexpectedly accepted external Reality settings")
	}

	extSnell := Node{
		Name: "已发现 Snell v4 · 6160", Protocol: ProtocolSnell, ListenPort: 6160,
		Snell: &SnellSpec{Version: 4, PSK: "shortpsk", ObfsMode: "http"},
	}
	if err := extSnell.ValidateExternal(); err != nil {
		t.Fatalf("ValidateExternal rejected valid unmanaged Snell v4 node: %v", err)
	}
	if err := extSnell.Validate(); err == nil {
		t.Fatal("managed Validate unexpectedly accepted Snell v4 / short PSK")
	}

	// Control characters and disallowed transport settings remain forbidden for external nodes too.
	badCtrl := extSnell
	badCtrl.Snell = &SnellSpec{Version: 4, PSK: "bad\npsk"}
	if err := badCtrl.ValidateExternal(); err == nil {
		t.Fatal("ValidateExternal accepted control character in Snell PSK")
	}
	badTransport := extReality
	badTransport.Reality = &RealitySpec{
		UUID:            "2f021724-15a1-4e7f-b98a-3e40b7016f26",
		HandshakeServer: "198.51.100.10", HandshakePort: 443, ServerName: "cdn.cloudflare.com",
		PrivateKey: "priv", PublicKey: "pub", Fingerprint: "chrome", Transport: "tcp",
		TransportSettings: map[string]string{"sni": "tampered"},
	}
	if err := badTransport.ValidateExternal(); err == nil {
		t.Fatal("ValidateExternal accepted disallowed Reality transport setting")
	}
}
