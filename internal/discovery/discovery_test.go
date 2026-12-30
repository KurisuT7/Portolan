package discovery

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/KurisuT7/Portolan/internal/model"
)

func TestScanSingBoxRealityAndShadowsocks(t *testing.T) {
	privateKey := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	config := fmt.Sprintf(`{
		// Comments are accepted by sing-box and should not break discovery.
		"inbounds": [
			{
				"type": "vless", "tag": "reality-existing", "listen_port": 443,
				"users": [{"uuid": "2f021724-15a1-4e7f-b98a-3e40b7016f26", "flow": "xtls-rprx-vision"}],
				"tls": {"enabled": true, "server_name": "aws.amazon.com", "reality": {
					"enabled": true, "handshake": {"server": "aws.amazon.com", "server_port": 443},
					"private_key": %q, "short_id": ["01234567"]
				}}
			},
			{
				"type": "shadowsocks", "tag": "ss-existing", "listen_port": 24443,
				"method": "2022-blake3-aes-256-gcm", "password": "server-key",
				"users": [{"name": "primary", "password": "user-key"}]
			}
		]
	}`, privateKey)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	report := Scan(context.Background(), Options{Paths: []string{path}})
	if len(report.Items) != 2 {
		t.Fatalf("discovered %d nodes, warnings=%v", len(report.Items), report.Warnings)
	}
	if report.Items[0].Protocol != model.ProtocolReality || report.Items[0].Reality.PublicKey == "" || report.Items[0].Managed {
		t.Fatalf("unexpected Reality discovery: %#v", report.Items[0])
	}
	if report.Items[1].Protocol != model.ProtocolShadowsocks || report.Items[1].SS.Password != "server-key:user-key" {
		t.Fatalf("unexpected Shadowsocks discovery: %#v", report.Items[1])
	}
}

func TestScanStandaloneSnellV5(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snell-server.conf")
	config := "[snell-server]\nlisten = ::0:60735\npsk = 0123456789abcdef\nipv6 = true\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	report := Scan(context.Background(), Options{Paths: []string{path}, SnellVersion: 5})
	if len(report.Items) != 1 || len(report.Warnings) != 0 {
		t.Fatalf("unexpected Snell report: %#v", report)
	}
	node := report.Items[0]
	if node.Protocol != model.ProtocolSnell || node.ListenPort != 60735 || node.Snell.Version != 5 || node.Snell.PSK != "0123456789abcdef" {
		t.Fatalf("unexpected Snell node: %#v", node)
	}
}

func TestScanSingBoxHardenedParserAndExternalValidation(t *testing.T) {
	privateKey := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{11}, 32))
	longCJKTag := "日本东京高速中转节点测试名称超长标签一二三四五六七八九十甲乙丙丁"
	config := fmt.Sprintf(`{
		/* multi-line block comment
		   with // inside and "quotes" */
		"inbounds": [
			{
				"type": "hysteria2",
				"tag": "unsupported-with-incompatible-fields",
				"listen_port": 8443,
				"users": {"not": "an array"}
			},
			{
				"type": "vless",
				"tag": %q,
				"listen_port": 443,
				"users": [{"uuid": "2f021724-15a1-4e7f-b98a-3e40b7016f26"}],
				"tls": {
					"enabled": true,
					"server_name": "cdn.cloudflare.com",
					"reality": {
						"enabled": true,
						"handshake": {"server": "198.51.100.10", "server_port": 443},
						"private_key": %q,
						"short_id": "a1b2"
					}
				}
			},
			{
				"type": "vless",
				"tag": "reality-no-short-id",
				"listen_port": 8444,
				"users": [{"uuid": "2f021724-15a1-4e7f-b98a-3e40b7016f26"}],
				"tls": {
					"enabled": true,
					"server_name": "edge.example.com",
					"reality": {
						"enabled": true,
						"handshake": {"server": "origin.example.com", "server_port": 443},
						"private_key": %q
					}
				}
			},
			{
				/* inline block comment */
				"type": "shadowsocks",
				"tag": "ss-range",
				"listen_ports": ["24500:24501", "24510"],
				"method": "aes-256-gcm",
				"password": "secret-password"
			}
		]
	}`, longCJKTag, privateKey, privateKey)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	report := Scan(context.Background(), Options{Paths: []string{path}})
	if len(report.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", report.Warnings)
	}
	if len(report.Items) != 5 {
		t.Fatalf("discovered %d nodes, want 5: %#v", len(report.Items), report.Items)
	}
	if len(report.Items[0].Name) > 96 || report.Items[0].ListenPort != 443 || len(report.Items[0].Reality.ShortIDs) != 1 || report.Items[0].Reality.ShortIDs[0] != "a1b2" {
		t.Fatalf("unexpected first Reality node: %#v", report.Items[0])
	}
	if report.Items[1].ListenPort != 8444 || len(report.Items[1].Reality.ShortIDs) != 0 {
		t.Fatalf("unexpected empty-short-id Reality node: %#v", report.Items[1])
	}
	gotPorts := []uint16{report.Items[2].ListenPort, report.Items[3].ListenPort, report.Items[4].ListenPort}
	if gotPorts[0] != 24500 || gotPorts[1] != 24501 || gotPorts[2] != 24510 {
		t.Fatalf("unexpected listen_ports expansion: %v", gotPorts)
	}
}

func TestScanStandaloneSnellV4AndShortPSKAndPATHBinary(t *testing.T) {
	dir := t.TempDir()
	v4Conf := filepath.Join(dir, "snell-v4.conf")
	if err := os.WriteFile(v4Conf, []byte("[snell-server]\nlisten = 0.0.0.0:60740\npsk = shortpsk10\nversion = 4\nobfs = http\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report := Scan(context.Background(), Options{Paths: []string{v4Conf}})
	if len(report.Items) != 1 || len(report.Warnings) != 0 {
		t.Fatalf("unexpected Snell v4 report: %#v", report)
	}
	node := report.Items[0]
	if node.Snell.Version != 4 || node.Snell.PSK != "shortpsk10" || node.Snell.ObfsMode != "http" {
		t.Fatalf("unexpected Snell v4 node: %#v", node)
	}

	// Binary detected via versionPattern supports v4.
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	snellBin := filepath.Join(binDir, "snell-server")
	if err := os.WriteFile(snellBin, []byte("#!/bin/sh\necho 'snell-server v4.1.1'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	prevVerify := verifySnellBinary
	verifySnellBinary = func(path string) bool { return path == snellBin }
	t.Cleanup(func() { verifySnellBinary = prevVerify })

	implicitConf := filepath.Join(dir, "snell-implicit.conf")
	if err := os.WriteFile(implicitConf, []byte("[snell-server]\nlisten = ::0:60741\npsk = tinypsk\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report = Scan(context.Background(), Options{Paths: []string{implicitConf}, SnellBinaries: []string{snellBin}})
	if len(report.Items) != 1 || report.Items[0].Snell.Version != 4 {
		t.Fatalf("unexpected probed Snell v4 report: %#v", report)
	}
}
