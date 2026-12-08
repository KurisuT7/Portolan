package configgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/KurisuT7/Portolan/internal/model"
)

// Run with SING_BOX_BIN set to a real sing-box binary. The normal test suite
// remains hermetic; CI opts into this compatibility check with a pinned release.
func TestGeneratedFragmentsPassSingBoxCheck(t *testing.T) {
	binary := os.Getenv("SING_BOX_BIN")
	if binary == "" {
		t.Skip("SING_BOX_BIN is not set")
	}
	root := t.TempDir()
	confDir := filepath.Join(root, "conf.d")
	if err := os.MkdirAll(confDir, 0o700); err != nil {
		t.Fatal(err)
	}
	base, err := BaseConfig()
	if err != nil {
		t.Fatal(err)
	}
	basePath := filepath.Join(root, "00-base.json")
	if err := os.WriteFile(basePath, base, 0o600); err != nil {
		t.Fatal(err)
	}
	port := uint16(22000)
	for _, method := range model.ShadowsocksMethods {
		password, err := ShadowsocksPassword(method)
		if err != nil {
			t.Fatal(err)
		}
		node := model.Node{ID: "ss_" + strconv.Itoa(int(port)), Name: method, Protocol: model.ProtocolShadowsocks, ListenPort: port, Enabled: true,
			SS: &model.SSSpec{Method: method, Password: password, AllowInsecure: method == "none"}}
		writeNodeFixture(t, confDir, node)
		port++
	}
	privateKey, publicKey, err := RealityKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	uuid, _ := NewUUID()
	shortID, _ := RandomShortID()
	for _, transport := range []string{"tcp", "http", "ws", "grpc", "httpupgrade"} {
		settings := map[string]string{}
		flow := ""
		switch transport {
		case "tcp":
			flow = "xtls-rprx-vision"
		case "http", "ws", "httpupgrade":
			settings["path"] = "/edge"
			settings["host"] = "aws.amazon.com"
		case "grpc":
			settings["service_name"] = "edge"
		}
		node := model.Node{ID: "reality_" + transport, Name: "Reality " + transport, Protocol: model.ProtocolReality, ListenPort: port, Enabled: true,
			Reality: &model.RealitySpec{UUID: uuid, Flow: flow, HandshakeServer: "aws.amazon.com", HandshakePort: 443,
				ServerName: "aws.amazon.com", PrivateKey: privateKey, PublicKey: publicKey, ShortIDs: []string{shortID},
				Fingerprint: "chrome", Transport: transport, TransportSettings: settings}}
		writeNodeFixture(t, confDir, node)
		port++
	}
	writeNodeFixture(t, confDir, model.Node{ID: "snell_5", Name: "Snell 5", Protocol: model.ProtocolSnell, ListenPort: port, Enabled: true,
		Snell: &model.SnellSpec{Version: 5, PSK: "correct-horse-battery", ObfsMode: "http"}})
	port++
	writeNodeFixture(t, confDir, model.Node{ID: "snell_6", Name: "Snell 6", Protocol: model.ProtocolSnell, ListenPort: port, Enabled: true,
		Snell: &model.SnellSpec{Version: 6, PSK: "correct-horse-battery", Mode: "default"}})
	port++
	stls := &model.ShadowTLSSpec{Password: "shadow-tls-password", HandshakeServer: "aws.amazon.com", HandshakePort: 443}
	writeNodeFixture(t, confDir, model.Node{ID: "ss_shadowtls", Name: "SS ShadowTLS", Protocol: model.ProtocolShadowsocks, ListenPort: port, Enabled: true,
		SS: &model.SSSpec{Method: "2022-blake3-aes-128-gcm", Password: "8JCsPssfgS8tiRwiMlhARg=="}, ShadowTLS: stls})
	port++
	writeNodeFixture(t, confDir, model.Node{ID: "snell_shadowtls", Name: "Snell ShadowTLS", Protocol: model.ProtocolSnell, ListenPort: port, Enabled: true,
		Snell: &model.SnellSpec{Version: 5, PSK: "correct-horse-battery"}, ShadowTLS: stls})
	port++
	forward, err := ForwardFragment(model.Forward{ID: "forward", Name: "forward", ListenPort: port, Networks: []string{"tcp", "udp"},
		TargetHost: "[2001:0db8::20]", TargetPort: 443, Engine: model.ForwardSingBox, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "20-forward.json"), forward, 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "check", "-c", basePath, "-C", confDir)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("sing-box rejected generated compatibility matrix: %v\n%s", err, output)
	}

	// Verify generated sing-box client JSON configs (Reality, Shadowsocks, and ShadowTLS-wrapped Shadowsocks).
	clientItems := []ExportItem{
		{
			Node: model.Node{
				ID: "client_ss", Name: "Client SS", Protocol: model.ProtocolShadowsocks, ListenPort: 22100, Enabled: true,
				SS: &model.SSSpec{Method: "2022-blake3-aes-256-gcm", Password: "6dTK/AU6smBCNgj3ixv9B7kiCIDI2v+KGeqI2LPo++w="},
			},
			Endpoint: PublishedEndpoint{Address: "203.0.113.10", Port: 22100, Name: "Client SS"},
		},
		{
			Node: model.Node{
				ID: "client_ss_stls", Name: "Client SS ShadowTLS", Protocol: model.ProtocolShadowsocks, ListenPort: 22101, Enabled: true,
				SS:        &model.SSSpec{Method: "2022-blake3-aes-128-gcm", Password: "8JCsPssfgS8tiRwiMlhARg=="},
				ShadowTLS: stls,
			},
			Endpoint: PublishedEndpoint{Address: "203.0.113.11", Port: 22101, Name: "Client SS ShadowTLS"},
		},
	}
	for _, transport := range []string{"tcp", "http", "ws", "grpc", "httpupgrade"} {
		settings := map[string]string{}
		flow := ""
		switch transport {
		case "tcp":
			flow = "xtls-rprx-vision"
		case "http", "ws", "httpupgrade":
			settings["path"] = "/edge"
			settings["host"] = "aws.amazon.com"
		case "grpc":
			settings["service_name"] = "edge"
		}
		clientItems = append(clientItems, ExportItem{
			Node: model.Node{
				ID: "client_reality_" + transport, Name: "Client Reality " + transport, Protocol: model.ProtocolReality, ListenPort: 22200, Enabled: true,
				Reality: &model.RealitySpec{
					UUID: uuid, Flow: flow, HandshakeServer: "aws.amazon.com", HandshakePort: 443,
					ServerName: "aws.amazon.com", PrivateKey: privateKey, PublicKey: publicKey, ShortIDs: []string{shortID},
					Fingerprint: "chrome", Transport: transport, TransportSettings: settings,
				},
			},
			Endpoint: PublishedEndpoint{Address: "203.0.113.12", Port: 22200, Name: "Client Reality " + transport},
		})
	}
	batch, err := ExportBatch(ExportFormatSingBox, clientItems)
	if err != nil {
		t.Fatal(err)
	}
	clientPath := filepath.Join(root, "client-outbounds.json")
	if err := os.WriteFile(clientPath, []byte(batch.Content), 0o600); err != nil {
		t.Fatal(err)
	}
	clientCheck := exec.Command(binary, "check", "-c", clientPath)
	if output, err := clientCheck.CombinedOutput(); err != nil {
		t.Fatalf("sing-box rejected generated client config: %v\n%s\n%s", err, output, batch.Content)
	}
}

func writeNodeFixture(t *testing.T, directory string, node model.Node) {
	t.Helper()
	data, err := NodeFragment(node)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "10-"+node.ID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}
