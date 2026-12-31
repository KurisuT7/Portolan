package configgen

import (
	"net/url"
	"strings"
	"testing"

	"github.com/KurisuT7/Portolan/internal/model"
)

func TestRealityExportUsesShareLinkParameterNames(t *testing.T) {
	privateKey, publicKey, err := RealityKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	node := model.Node{ID: "grpc", Name: "gRPC", Protocol: model.ProtocolReality, ListenPort: 443, Reality: &model.RealitySpec{
		UUID: "6d1f0d6e-2f1c-4c55-9b5f-6a0c1e7b8f10", HandshakeServer: "aws.amazon.com", HandshakePort: 443,
		ServerName: "aws.amazon.com", PrivateKey: privateKey, PublicKey: publicKey, ShortIDs: []string{"0123456789abcdef"},
		Fingerprint: "chrome", Transport: "grpc", TransportSettings: map[string]string{"service_name": "edge"},
	}}
	export, err := ExportClient(node, PublishedEndpoint{Address: "203.0.113.9", Port: 443, Name: "Tokyo"})
	if err != nil {
		t.Fatal(err)
	}
	link, err := url.Parse(export.URI)
	if err != nil {
		t.Fatal(err)
	}
	query := link.Query()
	if query.Get("serviceName") != "edge" || query.Has("service_name") || query.Get("type") != "grpc" {
		t.Fatalf("unexpected gRPC share link: %s", export.URI)
	}
}

func TestRealityExportRejectsCoreParameterOverride(t *testing.T) {
	privateKey, publicKey, err := RealityKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	endpoint := PublishedEndpoint{Address: "203.0.113.9", Port: 443, Name: "Tokyo"}
	for _, key := range []string{"security", "encryption", "sni", "fp", "pbk", "sid", "type", "flow", "custom"} {
		t.Run(key, func(t *testing.T) {
			node := model.Node{ID: "reality", Name: "Reality", Protocol: model.ProtocolReality, ListenPort: 443, Reality: &model.RealitySpec{
				UUID: "6d1f0d6e-2f1c-4c55-9b5f-6a0c1e7b8f10", HandshakeServer: "aws.amazon.com", HandshakePort: 443,
				ServerName: "aws.amazon.com", PrivateKey: privateKey, PublicKey: publicKey, ShortIDs: []string{"0123456789abcdef"},
				Fingerprint: "chrome", Transport: "grpc",
				TransportSettings: map[string]string{"service_name": "edge", key: "tampered"},
			}}
			if _, err := ExportClient(node, endpoint); err == nil {
				t.Fatalf("ExportClient accepted disallowed transport setting %q", key)
			}
		})
	}
}

func TestShadowsocksExportEncodingFollowsSIP002(t *testing.T) {
	endpoint := PublishedEndpoint{Address: "203.0.113.9", Port: 8388, Name: "edge"}
	modern := model.Node{ID: "ss2022", Name: "ss2022", Protocol: model.ProtocolShadowsocks, ListenPort: 8388,
		SS: &model.SSSpec{Method: "2022-blake3-aes-256-gcm", Password: "6dTK/AU6smBCNgj3ixv9B7kiCIDI2v+KGeqI2LPo++w="}}
	export, err := ExportClient(modern, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	want := "ss://2022-blake3-aes-256-gcm:6dTK%2FAU6smBCNgj3ixv9B7kiCIDI2v%2BKGeqI2LPo%2B%2Bw%3D@203.0.113.9:8388#edge"
	if export.URI != want {
		t.Fatalf("AEAD-2022 link = %s, want %s", export.URI, want)
	}

	classic := model.Node{ID: "aead", Name: "aead", Protocol: model.ProtocolShadowsocks, ListenPort: 8388,
		SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret"}}
	export, err = ExportClient(classic, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if export.URI != "ss://YWVzLTI1Ni1nY206c2VjcmV0@203.0.113.9:8388#edge" {
		t.Fatalf("AEAD link should keep Base64URL user info: %s", export.URI)
	}
}

func TestShadowsocksExportSurgeLine(t *testing.T) {
	endpoint := PublishedEndpoint{Address: "203.0.113.9", Port: 8388, Name: "edge"}
	tests := []struct {
		name string
		spec model.SSSpec
		want string
	}{
		{"AEAD-2022 key is quoted", model.SSSpec{Method: "2022-blake3-aes-128-gcm", Password: "8JCsPssfgS8tiRwiMlhARg=="},
			`edge = ss, 203.0.113.9, 8388, encrypt-method=2022-blake3-aes-128-gcm, password="8JCsPssfgS8tiRwiMlhARg==", udp-relay=true`},
		{"AEAD", model.SSSpec{Method: "xchacha20-ietf-poly1305", Password: "secret"},
			`edge = ss, 203.0.113.9, 8388, encrypt-method=xchacha20-ietf-poly1305, password="secret", udp-relay=true`},
		{"method Surge lacks", model.SSSpec{Method: "2022-blake3-chacha20-poly1305", Password: "6dTK/AU6smBCNgj3ixv9B7kiCIDI2v+KGeqI2LPo++w="}, ""},
		{"password that cannot be quoted", model.SSSpec{Method: "aes-256-gcm", Password: `se"cret`}, ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			node := model.Node{ID: "ss", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 8388, SS: &test.spec}
			export, err := ExportClient(node, endpoint)
			if err != nil {
				t.Fatal(err)
			}
			if export.SurgeLine != test.want {
				t.Fatalf("Surge line = %q, want %q", export.SurgeLine, test.want)
			}
			if export.URI == "" {
				t.Fatal("the share link must remain available")
			}
		})
	}
}

func TestSnellExportUsesSurgeParameters(t *testing.T) {
	tests := []struct {
		name   string
		spec   model.SnellSpec
		want   string
		reject string
	}{
		{"v5 http obfuscation", model.SnellSpec{Version: 5, PSK: "correct-horse-battery", ObfsMode: "http"}, ", obfs=http", "mode="},
		{"v5 without obfuscation", model.SnellSpec{Version: 5, PSK: "correct-horse-battery", ObfsMode: "none"}, "version=5", "obfs="},
		{"v6 unshaped", model.SnellSpec{Version: 6, PSK: "correct-horse-battery", Mode: "unshaped"}, ", mode=unshaped", "obfs="},
		{"v6 default", model.SnellSpec{Version: 6, PSK: "correct-horse-battery", Mode: "default"}, "version=6", "mode="},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			node := model.Node{ID: "snell", Name: "Snell", Protocol: model.ProtocolSnell, ListenPort: 6160, Snell: &test.spec}
			export, err := ExportClient(node, PublishedEndpoint{Address: "203.0.113.9", Port: 6160, Name: "Snell"})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(export.SurgeLine, "Snell = snell, 203.0.113.9, 6160, psk=correct-horse-battery, ") ||
				!strings.Contains(export.SurgeLine, test.want) || strings.Contains(export.SurgeLine, test.reject) {
				t.Fatalf("Surge line = %q", export.SurgeLine)
			}
		})
	}
}

func TestShadowTLSExports(t *testing.T) {
	stls := &model.ShadowTLSSpec{Password: "stls-Password_1", HandshakeServer: "aws.amazon.com", HandshakePort: 443}
	ss := model.Node{ID: "ss", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 443, ShadowTLS: stls,
		SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret"}}
	export, err := ExportClient(ss, PublishedEndpoint{Address: "203.0.113.9", Port: 443, Name: "edge"})
	if err != nil {
		t.Fatal(err)
	}
	want := "ss://YWVzLTI1Ni1nY206c2VjcmV0@203.0.113.9:443/?plugin=shadow-tls%3Bhost%3Daws.amazon.com%3Bpassword%3Dstls-Password_1%3Bversion%3D3#edge"
	if export.URI != want {
		t.Fatalf("ShadowTLS link = %s, want %s", export.URI, want)
	}
	if export.SurgeLine != `edge = ss, 203.0.113.9, 443, encrypt-method=aes-256-gcm, password="secret", udp-relay=true, shadow-tls-password=stls-Password_1, shadow-tls-sni=aws.amazon.com, shadow-tls-version=3` {
		t.Fatalf("Shadowsocks Surge line = %q", export.SurgeLine)
	}

	snell := model.Node{ID: "snell", Name: "Snell", Protocol: model.ProtocolSnell, ListenPort: 443, ShadowTLS: stls,
		Snell: &model.SnellSpec{Version: 5, PSK: "correct-horse-battery"}}
	export, err = ExportClient(snell, PublishedEndpoint{Address: "203.0.113.9", Port: 443, Name: "Snell"})
	if err != nil {
		t.Fatal(err)
	}
	if export.SurgeLine != "Snell = snell, 203.0.113.9, 443, psk=correct-horse-battery, version=5, shadow-tls-password=stls-Password_1, shadow-tls-sni=aws.amazon.com, shadow-tls-version=3" {
		t.Fatalf("Surge line = %q", export.SurgeLine)
	}
}

func TestShadowTLSEscapesSIP003OptionsAndDropsUnsafeSurgeLine(t *testing.T) {
	endpoint := PublishedEndpoint{Address: "203.0.113.9", Port: 443, Name: "edge"}

	t.Run("SIP003 delimiters escaped in order", func(t *testing.T) {
		stls := &model.ShadowTLSSpec{
			Password:        `pw\;host=evil.example.com\end`,
			HandshakeServer: "aws.amazon.com",
			HandshakePort:   443,
		}
		node := model.Node{
			ID: "ss", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 443,
			ShadowTLS: stls, SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret"},
		}
		export, err := ExportClient(node, endpoint)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := url.Parse(export.URI)
		if err != nil {
			t.Fatal(err)
		}
		gotPlugin := parsed.Query().Get("plugin")
		wantPlugin := `shadow-tls;host=aws.amazon.com;password=pw\\\;host\=evil.example.com\\end;version=3`
		if gotPlugin != wantPlugin {
			t.Fatalf("plugin = %q, want %q", gotPlugin, wantPlugin)
		}
		if export.SurgeLine == "" {
			t.Fatal("printable punctuation without Surge delimiters should keep Surge line")
		}
	})

	t.Run("unsafe ShadowTLS password omits Surge line while keeping ss URI", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			password string
		}{
			{"comma", "pass,tfo=true"},
			{"space", "pass word"},
			{"double quote", `pass"word`},
			{"single quote", "pass'word"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				node := model.Node{
					ID: "ss", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 443,
					ShadowTLS: &model.ShadowTLSSpec{Password: tc.password, HandshakeServer: "aws.amazon.com", HandshakePort: 443},
					SS:        &model.SSSpec{Method: "aes-256-gcm", Password: "secret"},
				}
				export, err := ExportClient(node, endpoint)
				if err != nil {
					t.Fatal(err)
				}
				if export.SurgeLine != "" {
					t.Fatalf("Surge line = %q, want empty", export.SurgeLine)
				}
				if !strings.HasPrefix(export.URI, "ss://") {
					t.Fatalf("expected ss URI to remain available, got %q", export.URI)
				}
			})
		}
	})

	t.Run("direct surgeShadowsocksLine rejects control characters", func(t *testing.T) {
		for _, password := range []string{"pass\nline", "pass\tword", "pass\x00word", "pass\x7fword"} {
			node := model.Node{
				ID: "ss", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 443,
				ShadowTLS: &model.ShadowTLSSpec{Password: password, HandshakeServer: "aws.amazon.com", HandshakePort: 443},
				SS:        &model.SSSpec{Method: "aes-256-gcm", Password: "secret"},
			}
			if got := surgeShadowsocksLine(node, endpoint); got != "" {
				t.Fatalf("surgeShadowsocksLine(%q) = %q, want empty", password, got)
			}
		}
	})
}

func TestExportClientGuardsSurgeLinesAgainstInjection(t *testing.T) {
	t.Parallel()
	endpoint := PublishedEndpoint{Address: "203.0.113.9", Port: 6160, Name: "Tokyo Edge"}
	validSnell := model.Node{
		ID: "snell", Name: "Snell", Protocol: model.ProtocolSnell, ListenPort: 6160,
		Snell: &model.SnellSpec{Version: 5, PSK: "0123456789abcdef"},
	}
	validSS := model.Node{
		ID: "ss", Name: "SS", Protocol: model.ProtocolShadowsocks, ListenPort: 8388,
		SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret"},
	}

	t.Run("rejects invalid published endpoint fields", func(t *testing.T) {
		for _, bad := range []PublishedEndpoint{
			{Address: "203.0.113.9\nEvil = direct", Port: 6160, Name: "Snell"},
			{Address: "203.0.113.9,tfo=true", Port: 6160, Name: "Snell"},
			{Address: "203.0.113.9", Port: 0, Name: "Snell"},
			{Address: "203.0.113.9", Port: 6160, Name: "Snell\nEvil = direct"},
			{Address: "203.0.113.9", Port: 6160, Name: "Snell\rEvil = direct"},
			{Address: "203.0.113.9", Port: 6160, Name: "   "},
		} {
			if _, err := ExportClient(validSnell, bad); err == nil {
				t.Errorf("ExportClient accepted invalid endpoint %+v", bad)
			}
		}
	})

	t.Run("omits Surge line for names with Surge delimiters while keeping ss URI", func(t *testing.T) {
		for _, name := range []string{"edge=http,198.51.100.1,80", "edge,tfo=true"} {
			ssExport, err := ExportClient(validSS, PublishedEndpoint{Address: "203.0.113.9", Port: 8388, Name: name})
			if err != nil {
				t.Fatalf("ExportClient(ss, %q) err = %v", name, err)
			}
			if ssExport.SurgeLine != "" {
				t.Fatalf("expected empty SS SurgeLine for %q, got %q", name, ssExport.SurgeLine)
			}
			if !strings.HasPrefix(ssExport.URI, "ss://") {
				t.Fatalf("expected ss URI to remain available, got %q", ssExport.URI)
			}

			snellExport, err := ExportClient(validSnell, PublishedEndpoint{Address: "203.0.113.9", Port: 6160, Name: name})
			if err != nil {
				t.Fatalf("ExportClient(snell, %q) err = %v", name, err)
			}
			if snellExport.SurgeLine != "" {
				t.Fatalf("expected empty Snell SurgeLine for %q, got %q", name, snellExport.SurgeLine)
			}
		}
	})

	t.Run("omits Snell Surge line when PSK or ShadowTLS password contains Surge delimiters", func(t *testing.T) {
		for _, psk := range []string{"0123456789ab,tfo=true", "0123456789ab cdef", `0123456789ab"cd`, "0123456789ab'cd"} {
			node := validSnell
			node.Snell = &model.SnellSpec{Version: 5, PSK: psk}
			export, err := ExportClient(node, endpoint)
			if err != nil {
				t.Fatalf("ExportClient(snell psk=%q) err = %v", psk, err)
			}
			if export.SurgeLine != "" {
				t.Fatalf("expected empty Snell SurgeLine for PSK %q, got %q", psk, export.SurgeLine)
			}
		}

		for _, pw := range []string{"pass,tfo=true", "pass word", `pass"word`, "pass'word"} {
			node := validSnell
			node.ShadowTLS = &model.ShadowTLSSpec{Password: pw, HandshakeServer: "aws.amazon.com", HandshakePort: 443}
			export, err := ExportClient(node, endpoint)
			if err != nil {
				t.Fatalf("ExportClient(snell stls=%q) err = %v", pw, err)
			}
			if export.SurgeLine != "" {
				t.Fatalf("expected empty Snell SurgeLine for ShadowTLS password %q, got %q", pw, export.SurgeLine)
			}
		}
	})

	t.Run("defense-in-depth Surge builders reject embedded control chars", func(t *testing.T) {
		snellWithNewline := validSnell
		snellWithNewline.Snell = &model.SnellSpec{Version: 5, PSK: "0123456789ab\nEvil = direct"}
		if got := surgeSnellLine(snellWithNewline, endpoint); got != "" {
			t.Fatalf("surgeSnellLine allowed newline PSK: %q", got)
		}
		if got := surgeSnellLine(validSnell, PublishedEndpoint{Address: "203.0.113.9", Port: 6160, Name: "a\nb"}); got != "" {
			t.Fatalf("surgeSnellLine allowed newline name: %q", got)
		}

		ssWithNewline := validSS
		ssWithNewline.SS = &model.SSSpec{Method: "aes-256-gcm", Password: "secret\nEvil = direct"}
		if got := surgeShadowsocksLine(ssWithNewline, endpoint); got != "" {
			t.Fatalf("surgeShadowsocksLine allowed newline password: %q", got)
		}
		if got := surgeShadowsocksLine(validSS, PublishedEndpoint{Address: "203.0.113.9", Port: 8388, Name: "a\nb"}); got != "" {
			t.Fatalf("surgeShadowsocksLine allowed newline name: %q", got)
		}
	})
}

func TestExportClientSupportsExternalRealityWithoutShortIDAndSnellV4(t *testing.T) {
	t.Parallel()
	privateKey, publicKey, err := RealityKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	externalReality := model.Node{
		ID: "ext_reality", Name: "已发现 · Reality", Protocol: model.ProtocolReality, ListenPort: 443, Managed: false,
		Reality: &model.RealitySpec{
			UUID:            "6d1f0d6e-2f1c-4c55-9b5f-6a0c1e7b8f10",
			HandshakeServer: "198.51.100.10", HandshakePort: 443, ServerName: "cdn.cloudflare.com",
			PrivateKey: privateKey, PublicKey: publicKey, ShortIDs: nil, Fingerprint: "chrome", Transport: "tcp",
		},
	}
	export, err := ExportClient(externalReality, PublishedEndpoint{Address: "203.0.113.9", Port: 443, Name: "Ext Reality"})
	if err != nil {
		t.Fatalf("ExportClient external Reality failed: %v", err)
	}
	parsed, err := url.Parse(export.URI)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Query().Has("sid") || parsed.Query().Get("sni") != "cdn.cloudflare.com" {
		t.Fatalf("unexpected external Reality URI: %s", export.URI)
	}

	externalSnellV4 := model.Node{
		ID: "ext_snell", Name: "已发现 Snell v4 · 6160", Protocol: model.ProtocolSnell, ListenPort: 6160, Managed: false,
		Snell: &model.SnellSpec{Version: 4, PSK: "shortpsk10", ObfsMode: "http"},
	}
	snellExport, err := ExportClient(externalSnellV4, PublishedEndpoint{Address: "203.0.113.9", Port: 6160, Name: "Ext Snell"})
	if err != nil {
		t.Fatalf("ExportClient external Snell v4 failed: %v", err)
	}
	if snellExport.SurgeLine != "Ext Snell = snell, 203.0.113.9, 6160, psk=shortpsk10, version=4, obfs=http" {
		t.Fatalf("unexpected external Snell v4 Surge line: %q", snellExport.SurgeLine)
	}
}
