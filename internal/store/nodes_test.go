package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/vault"
)

func TestDiscoveredProfileUsesReadableChinese(t *testing.T) {
	tests := []struct {
		name string
		node model.Node
		want string
	}{
		{
			name: "reality",
			node: model.Node{
				Protocol: model.ProtocolReality,
				Reality:  &model.RealitySpec{Flow: "xtls-rprx-vision"},
			},
			want: "外部 · REALITY · xtls-rprx-vision",
		},
		{
			name: "shadowsocks",
			node: model.Node{
				Protocol: model.ProtocolShadowsocks,
				SS:       &model.SSSpec{Method: "2022-blake3-aes-256-gcm"},
			},
			want: "外部 · 2022-blake3-aes-256-gcm",
		},
		{
			name: "snell",
			node: model.Node{
				Protocol: model.ProtocolSnell,
				Snell:    &model.SnellSpec{Version: 6},
			},
			want: "外部 · Snell v6",
		},
		{
			name: "unknown",
			node: model.Node{Protocol: model.Protocol("unknown")},
			want: "外部节点",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := discoveredProfile(test.node); got != test.want {
				t.Fatalf("discoveredProfile() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRepairLegacyDiscoveredProfile(t *testing.T) {
	tests := []struct {
		name    string
		profile string
		want    string
	}{
		{
			name:    "reality",
			profile: legacyRealityPrefix + "xtls-rprx-vision",
			want:    "外部 · REALITY · xtls-rprx-vision",
		},
		{
			name:    "shadowsocks",
			profile: legacyExternalPrefix + "2022-blake3-aes-256-gcm",
			want:    "外部 · 2022-blake3-aes-256-gcm",
		},
		{
			name:    "snell",
			profile: legacyExternalPrefix + "Snell v6",
			want:    "外部 · Snell v6",
		},
		{
			name:    "unknown",
			profile: legacyExternalNodeProfile,
			want:    "外部节点",
		},
		{
			name:    "unrelated",
			profile: "自定义节点",
			want:    "自定义节点",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := repairLegacyDiscoveredProfile(test.profile); got != test.want {
				t.Fatalf("repairLegacyDiscoveredProfile() = %q, want %q", got, test.want)
			}
		})
	}
}

func openTestNodeStore(t *testing.T, keyByte byte) *Store {
	t.Helper()
	secretVault, err := vault.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{keyByte}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(filepath.Join(t.TempDir(), "nodes.db"), secretVault)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = database.Close()
	})
	return database
}

func testSSNode(serverID, name string, port uint16, enabled bool) model.Node {
	return model.Node{
		ServerID:   serverID,
		Name:       name,
		Protocol:   model.ProtocolShadowsocks,
		ListenPort: port,
		Enabled:    enabled,
		SS:         &model.SSSpec{Method: "aes-256-gcm", Password: "secret"},
	}
}

func TestCreateNodePreservesDisabledState(t *testing.T) {
	t.Parallel()
	database := openTestNodeStore(t, 31)
	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Recovery", Address: "198.51.100.10"})
	if err != nil {
		t.Fatal(err)
	}

	disabled, err := database.CreateNode(ctx, testSSNode(server.ID, "Disabled Node", 0, false), "aes-256-gcm")
	if err != nil {
		t.Fatal(err)
	}
	if disabled.Enabled {
		t.Fatalf("CreateNode forced Enabled=true on returned node: %+v", disabled)
	}
	if disabled.ListenPort == 0 {
		t.Fatalf("CreateNode did not allocate a listen port: %+v", disabled)
	}
	loaded, err := database.GetNode(ctx, disabled.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Enabled {
		t.Fatalf("CreateNode did not persist Enabled=false: %+v", loaded)
	}

	batch, _, err := database.CreateNodes(ctx, server.ID, []NodeCreate{
		{Node: testSSNode(server.ID, "Batch Node", 24010, false), Profile: "aes-256-gcm"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 1 || !batch[0].Enabled {
		t.Fatalf("CreateNodes should force Enabled=true, got %+v", batch)
	}
	loadedBatch, err := database.GetNode(ctx, batch[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !loadedBatch.Enabled {
		t.Fatalf("CreateNodes did not persist Enabled=true: %+v", loadedBatch)
	}
}

func TestCreateNodeForwardConflictVsNodeConstraintError(t *testing.T) {
	t.Parallel()
	database := openTestNodeStore(t, 32)
	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Edge", Address: "198.51.100.20"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: server.ID,
		Name:            "Ingress Forward",
		ListenPort:      24100,
		Networks:        []string{"tcp"},
		TargetHost:      "target.example.com",
		TargetPort:      443,
		Engine:          model.ForwardSingBox,
		Enabled:         true,
	}); err != nil {
		t.Fatal(err)
	}

	_, err = database.CreateNode(ctx, testSSNode(server.ID, "Forward Collision", 24100, true), "aes-256-gcm")
	if !errors.Is(err, ErrConflict) || IsConstraintError(err) {
		t.Fatalf("expected ErrConflict (not constraint error) on forward port collision, got %v", err)
	}

	if _, err := database.CreateNode(ctx, testSSNode(server.ID, "First Node", 24101, true), "aes-256-gcm"); err != nil {
		t.Fatal(err)
	}
	_, err = database.CreateNode(ctx, testSSNode(server.ID, "Duplicate Node", 24101, true), "aes-256-gcm")
	if !IsConstraintError(err) || errors.Is(err, ErrConflict) {
		t.Fatalf("expected SQLite constraint error on duplicate node port, got %v", err)
	}
}

func TestCreateNodesRollsBackOnError(t *testing.T) {
	t.Parallel()
	database := openTestNodeStore(t, 33)
	ctx := context.Background()
	server, _, err := database.CreateServer(ctx, model.Server{Name: "Batch", Address: "198.51.100.30"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateNode(ctx, testSSNode(server.ID, "Existing", 24200, true), "aes-256-gcm"); err != nil {
		t.Fatal(err)
	}

	_, _, err = database.CreateNodes(ctx, server.ID, []NodeCreate{
		{Node: testSSNode(server.ID, "Should Rollback", 24201, true), Profile: "aes-256-gcm"},
		{Node: testSSNode(server.ID, "Port Conflict", 24200, true), Profile: "aes-256-gcm"},
	})
	if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "第 2 个节点") {
		t.Fatalf("expected prefixed ErrConflict for node 2, got %v", err)
	}

	nodes, err := database.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Name != "Existing" {
		t.Fatalf("failed batch left partial nodes behind: %+v", nodes)
	}

	_, _, err = database.CreateNodes(ctx, server.ID, []NodeCreate{
		{Node: testSSNode(server.ID, "Auto Port Rollback", 0, true), Profile: "aes-256-gcm"},
		{Node: testSSNode(server.ID, "", 24202, true), Profile: "aes-256-gcm"},
	})
	if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "第 2 个节点") {
		t.Fatalf("expected prefixed ErrInvalidInput for node 2, got %v", err)
	}

	nodes, err = database.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Name != "Existing" {
		t.Fatalf("invalid batch item left partial nodes behind: %+v", nodes)
	}
}

func TestPortOccupiedExclusions(t *testing.T) {
	t.Parallel()
	database := openTestNodeStore(t, 34)
	ctx := context.Background()
	serverA, _, err := database.CreateServer(ctx, model.Server{Name: "A", Address: "198.51.100.40"})
	if err != nil {
		t.Fatal(err)
	}
	serverB, _, err := database.CreateServer(ctx, model.Server{Name: "B", Address: "198.51.100.41"})
	if err != nil {
		t.Fatal(err)
	}
	node, err := database.CreateNode(ctx, testSSNode(serverA.ID, "Node A", 24300, true), "aes-256-gcm")
	if err != nil {
		t.Fatal(err)
	}
	forward, err := database.CreateForward(ctx, model.Forward{
		IngressServerID: serverA.ID,
		Name:            "Forward A",
		ListenPort:      24301,
		Networks:        []string{"tcp"},
		TargetHost:      "target.example.com",
		TargetPort:      443,
		Engine:          model.ForwardSingBox,
		Enabled:         true,
	})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name             string
		serverID         string
		port             uint16
		excludeNodeID    string
		excludeForwardID string
		want             bool
	}{
		{name: "node occupied", serverID: serverA.ID, port: 24300, want: true},
		{name: "node excluded", serverID: serverA.ID, port: 24300, excludeNodeID: node.ID, want: false},
		{name: "unrelated forward excluded does not clear node", serverID: serverA.ID, port: 24300, excludeForwardID: forward.ID, want: true},
		{name: "forward occupied", serverID: serverA.ID, port: 24301, want: true},
		{name: "forward excluded", serverID: serverA.ID, port: 24301, excludeForwardID: forward.ID, want: false},
		{name: "unrelated node excluded does not clear forward", serverID: serverA.ID, port: 24301, excludeNodeID: node.ID, want: true},
		{name: "unused port", serverID: serverA.ID, port: 24302, want: false},
		{name: "different server", serverID: serverB.ID, port: 24300, want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := portOccupied(ctx, database.db, test.serverID, test.port, test.excludeNodeID, test.excludeForwardID)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("portOccupied() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestPrefixBatchNodeError(t *testing.T) {
	t.Parallel()
	if got := PrefixBatchNodeError(0, 2, nil); got != nil {
		t.Fatalf("expected nil, got %v", got)
	}
	baseInvalid := fmt.Errorf("%w: bad name", ErrInvalidInput)
	if got := PrefixBatchNodeError(0, 1, baseInvalid); got != baseInvalid {
		t.Fatalf("single-item batch should return original error, got %v", got)
	}
	prefixedInvalid := PrefixBatchNodeError(1, 2, baseInvalid)
	if !errors.Is(prefixedInvalid, ErrInvalidInput) || !strings.Contains(prefixedInvalid.Error(), "第 2 个节点：bad name") {
		t.Fatalf("unexpected prefixed invalid error: %v", prefixedInvalid)
	}
	baseConflict := fmt.Errorf("%w: port busy", ErrConflict)
	prefixedConflict := PrefixBatchNodeError(2, 3, baseConflict)
	if !errors.Is(prefixedConflict, ErrConflict) || !strings.Contains(prefixedConflict.Error(), "第 3 个节点：port busy") {
		t.Fatalf("unexpected prefixed conflict error: %v", prefixedConflict)
	}
	if got := PrefixBatchNodeError(1, 2, ErrNotFound); got != ErrNotFound {
		t.Fatalf("non-batchable error should pass through unchanged, got %v", got)
	}
}
