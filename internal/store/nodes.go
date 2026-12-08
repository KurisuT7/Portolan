package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
)

const (
	legacyExternalPrefix      = "\u6fb6\u682d\u5134 \u8def "
	legacyRealityPrefix       = legacyExternalPrefix + "REALITY \u8def "
	legacyExternalNodeProfile = "\u6fb6\u682d\u5134\u947a\u509c\u5063"
)

type NodeCreate struct {
	Node    model.Node
	Profile string
}

func (s *Store) CreateNode(ctx context.Context, node model.Node, profile string) (model.Node, error) {
	server, err := s.GetServer(ctx, node.ServerID)
	if err != nil {
		return model.Node{}, err
	}
	if node.ListenPort == 0 {
		port, err := availablePortFrom(ctx, s.db, server, "")
		if err != nil {
			return model.Node{}, err
		}
		node.ListenPort = port
	} else if !server.MapsHostPort(node.ListenPort) {
		return model.Node{}, fmt.Errorf("%w: 端口 %d 不在 %s 的端口映射内（%s）", ErrInvalidInput, node.ListenPort, server.Name, server.HostPortRanges())
	}
	node.Managed = true
	node.Source = ""
	if err := node.Validate(); err != nil {
		return model.Node{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if node.ID == "" {
		node.ID, err = randomID("node")
		if err != nil {
			return model.Node{}, err
		}
	}
	node.CreatedAt = time.Now().UTC()
	data, err := json.Marshal(node)
	if err != nil {
		return model.Node{}, err
	}
	sealed, err := s.vault.Seal(data, "node:"+node.ID)
	if err != nil {
		return model.Node{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Node{}, err
	}
	defer tx.Rollback()
	var usedByForward int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM forwards WHERE ingress_server_id=? AND listen_port=?`, node.ServerID, node.ListenPort).Scan(&usedByForward); err != nil {
		return model.Node{}, err
	}
	if usedByForward > 0 {
		return model.Node{}, fmt.Errorf("%w: 监听端口 %d 已被转发占用", ErrConflict, node.ListenPort)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO nodes(id,server_id,name,protocol,listen_port,enabled,managed,source,last_seen_at,profile,sealed_spec,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, node.ID, node.ServerID, node.Name, string(node.Protocol), node.ListenPort, node.Enabled,
		true, "", nil, profile, sealed, node.CreatedAt.Format(time.RFC3339Nano))
	if err != nil {
		return model.Node{}, err
	}
	return node, s.commitSync(ctx, tx, node.ServerID)
}

// CreateNodes inserts every node on serverID and queues one sync snapshot in a
// single transaction, so automatic port allocation avoids earlier items and a
// failure leaves no partial nodes behind.
func (s *Store) CreateNodes(ctx context.Context, serverID string, items []NodeCreate) ([]model.Node, time.Time, error) {
	if len(items) == 0 {
		return nil, time.Time{}, fmt.Errorf("%w: 至少添加一个节点", ErrInvalidInput)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer tx.Rollback()
	server, err := s.getServerFrom(ctx, tx, serverID)
	if err != nil {
		return nil, time.Time{}, err
	}
	createdAt := time.Now().UTC()
	created := make([]model.Node, 0, len(items))
	for index, item := range items {
		node := item.Node
		node.ServerID = serverID
		node.Managed = true
		node.Source = ""
		node.Enabled = true
		if node.ListenPort == 0 {
			port, err := availablePortFrom(ctx, tx, server, "")
			if err != nil {
				return nil, time.Time{}, prefixBatchNodeError(index, len(items), err)
			}
			node.ListenPort = port
		} else {
			if !server.MapsHostPort(node.ListenPort) {
				return nil, time.Time{}, prefixBatchNodeError(index, len(items),
					fmt.Errorf("%w: 端口 %d 不在 %s 的端口映射内（%s）", ErrInvalidInput, node.ListenPort, server.Name, server.HostPortRanges()))
			}
			var used int
			if err := tx.QueryRowContext(ctx, `SELECT
				(SELECT COUNT(*) FROM nodes WHERE server_id=? AND listen_port=?) +
				(SELECT COUNT(*) FROM forwards WHERE ingress_server_id=? AND listen_port=?)`,
				serverID, node.ListenPort, serverID, node.ListenPort).Scan(&used); err != nil {
				return nil, time.Time{}, err
			}
			if used > 0 {
				return nil, time.Time{}, prefixBatchNodeError(index, len(items),
					fmt.Errorf("%w: 监听端口 %d 已被节点或转发占用", ErrConflict, node.ListenPort))
			}
		}
		if err := node.Validate(); err != nil {
			return nil, time.Time{}, prefixBatchNodeError(index, len(items), fmt.Errorf("%w: %v", ErrInvalidInput, err))
		}
		if node.ID == "" {
			node.ID, err = randomID("node")
			if err != nil {
				return nil, time.Time{}, err
			}
		}
		node.CreatedAt = createdAt
		data, err := json.Marshal(node)
		if err != nil {
			return nil, time.Time{}, err
		}
		sealed, err := s.vault.Seal(data, "node:"+node.ID)
		if err != nil {
			return nil, time.Time{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO nodes(id,server_id,name,protocol,listen_port,enabled,managed,source,last_seen_at,profile,sealed_spec,created_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, node.ID, node.ServerID, node.Name, string(node.Protocol), node.ListenPort, node.Enabled,
			true, "", nil, item.Profile, sealed, node.CreatedAt.Format(time.RFC3339Nano)); err != nil {
			return nil, time.Time{}, err
		}
		created = append(created, node)
	}
	if err := s.commitSync(ctx, tx, serverID); err != nil {
		return nil, time.Time{}, err
	}
	return created, createdAt, nil
}

func prefixBatchNodeError(index, total int, err error) error {
	if total <= 1 || err == nil {
		return err
	}
	switch {
	case errors.Is(err, ErrInvalidInput):
		return fmt.Errorf("%w: 第 %d 个节点：%s", ErrInvalidInput, index+1, strings.TrimPrefix(err.Error(), ErrInvalidInput.Error()+": "))
	case errors.Is(err, ErrConflict):
		return fmt.Errorf("%w: 第 %d 个节点：%s", ErrConflict, index+1, strings.TrimPrefix(err.Error(), ErrConflict.Error()+": "))
	default:
		return err
	}
}

// UpdateNode replaces the name, port and protocol settings of a managed node
// without changing its identity. Forwards that lead to the node follow a port
// change, and every affected server receives a sync in the same transaction.
// The returned time is zero when nothing changed.
func (s *Store) UpdateNode(ctx context.Context, node model.Node, profile string) (model.Node, time.Time, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	defer tx.Rollback()
	var serverID, sealed, previousProfile string
	var managed bool
	if err := tx.QueryRowContext(ctx, `SELECT server_id,managed,sealed_spec,profile FROM nodes WHERE id=?`, node.ID).
		Scan(&serverID, &managed, &sealed, &previousProfile); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Node{}, time.Time{}, ErrNotFound
		}
		return model.Node{}, time.Time{}, err
	}
	if !managed {
		return model.Node{}, time.Time{}, ErrReadOnly
	}
	previous, err := s.openNode(node.ID, sealed)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	server, err := s.getServerFrom(ctx, tx, serverID)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	node.ServerID, node.CreatedAt = serverID, previous.CreatedAt
	node.Managed, node.Source, node.LastSeenAt = true, "", previous.LastSeenAt
	if node.ListenPort == 0 {
		port, err := availablePortFrom(ctx, tx, server, "")
		if err != nil {
			return model.Node{}, time.Time{}, err
		}
		node.ListenPort = port
	} else if !server.MapsHostPort(node.ListenPort) {
		return model.Node{}, time.Time{}, fmt.Errorf("%w: 端口 %d 不在 %s 的端口映射内（%s）", ErrInvalidInput, node.ListenPort, server.Name, server.HostPortRanges())
	}
	if err := node.Validate(); err != nil {
		return model.Node{}, time.Time{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	var used int
	if err := tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM nodes WHERE server_id=? AND listen_port=? AND id<>?) +
		(SELECT COUNT(*) FROM forwards WHERE ingress_server_id=? AND listen_port=?)`,
		serverID, node.ListenPort, node.ID, serverID, node.ListenPort).Scan(&used); err != nil {
		return model.Node{}, time.Time{}, err
	}
	if used > 0 {
		return model.Node{}, time.Time{}, fmt.Errorf("%w: 监听端口 %d 已被节点或转发占用", ErrConflict, node.ListenPort)
	}
	before, err := json.Marshal(previous)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	after, err := json.Marshal(node)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	if bytes.Equal(before, after) && profile == previousProfile {
		return previous, time.Time{}, tx.Commit()
	}
	sealed, err = s.vault.Seal(after, "node:"+node.ID)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE nodes SET name=?,listen_port=?,enabled=?,profile=?,sealed_spec=? WHERE id=?`,
		node.Name, node.ListenPort, node.Enabled, profile, sealed, node.ID); err != nil {
		return model.Node{}, time.Time{}, err
	}
	updatedAt := time.Now().UTC()
	// Forwards to the node dial its new port; their ingress servers are synced here.
	ingress, err := s.rerouteForwardsTx(ctx, tx, serverID, false)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	if !slices.Contains(ingress, serverID) {
		if err := s.enqueueSyncTx(ctx, tx, serverID); err != nil {
			return model.Node{}, time.Time{}, err
		}
		ingress = append(ingress, serverID)
	}
	return node, updatedAt, s.commitAndNotify(tx, ingress)
}

// SetNodeEnabled pauses or resumes a managed node, updating both the enabled
// column and sealed_spec in one transaction. When the state does not change,
// no sync job is queued and the returned time is zero.
func (s *Store) SetNodeEnabled(ctx context.Context, nodeID string, enabled bool) (model.Node, time.Time, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	defer tx.Rollback()
	var serverID, sealed string
	var managed, currentEnabled bool
	if err := tx.QueryRowContext(ctx, `SELECT server_id,managed,enabled,sealed_spec FROM nodes WHERE id=?`, nodeID).
		Scan(&serverID, &managed, &currentEnabled, &sealed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Node{}, time.Time{}, ErrNotFound
		}
		return model.Node{}, time.Time{}, err
	}
	if !managed {
		return model.Node{}, time.Time{}, ErrReadOnly
	}
	previous, err := s.openNode(nodeID, sealed)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	if previous.Enabled == enabled && currentEnabled == enabled {
		return previous, time.Time{}, tx.Commit()
	}
	node := previous
	node.Enabled = enabled
	data, err := json.Marshal(node)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	sealed, err = s.vault.Seal(data, "node:"+node.ID)
	if err != nil {
		return model.Node{}, time.Time{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE nodes SET enabled=?,sealed_spec=? WHERE id=?`,
		node.Enabled, sealed, node.ID); err != nil {
		return model.Node{}, time.Time{}, err
	}
	updatedAt := time.Now().UTC()
	if err := s.commitSync(ctx, tx, serverID); err != nil {
		return model.Node{}, time.Time{}, err
	}
	return node, updatedAt, nil
}

func (s *Store) ListNodes(ctx context.Context) ([]NodeSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,server_id,name,protocol,listen_port,enabled,managed,source,
		COALESCE(last_seen_at,''),profile,created_at FROM nodes ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []NodeSummary
	for rows.Next() {
		var node NodeSummary
		var protocol, lastSeen, created string
		if err := rows.Scan(&node.ID, &node.ServerID, &node.Name, &protocol, &node.ListenPort, &node.Enabled,
			&node.Managed, &node.Source, &lastSeen, &node.Profile, &created); err != nil {
			return nil, err
		}
		node.Protocol = model.Protocol(protocol)
		node.LastSeenAt, _ = time.Parse(time.RFC3339Nano, lastSeen)
		node.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		nodes = append(nodes, node)
	}
	return nodes, rows.Err()
}

func (s *Store) GetNode(ctx context.Context, nodeID string) (model.Node, error) {
	var sealed, source, lastSeen string
	var managed bool
	if err := s.db.QueryRowContext(ctx, `SELECT sealed_spec,managed,source,COALESCE(last_seen_at,'') FROM nodes WHERE id=?`, nodeID).
		Scan(&sealed, &managed, &source, &lastSeen); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Node{}, ErrNotFound
		}
		return model.Node{}, err
	}
	node, err := s.openNode(nodeID, sealed)
	if err != nil {
		return model.Node{}, err
	}
	node.Managed = managed
	node.Source = source
	node.LastSeenAt, _ = time.Parse(time.RFC3339Nano, lastSeen)
	return node, nil
}

func (s *Store) DeleteNode(ctx context.Context, nodeID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var serverID string
	var managed bool
	if err := tx.QueryRowContext(ctx, `SELECT server_id,managed FROM nodes WHERE id=?`, nodeID).Scan(&serverID, &managed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if !managed {
		return ErrReadOnly
	}
	dependents, err := forwardNames(ctx, tx, `SELECT name FROM forwards WHERE json_extract(spec_json,'$.target_node_id')=? ORDER BY name`, nodeID)
	if err != nil {
		return err
	}
	if len(dependents) > 0 {
		return fmt.Errorf("%w: 仍有 %d 条转发指向这个节点（%s），请先修改或删除这些转发", ErrConflict, len(dependents), strings.Join(dependents, "、"))
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM nodes WHERE id=?`, nodeID); err != nil {
		return err
	}
	if err := deleteTraffic(ctx, tx, TrafficNode, nodeID); err != nil {
		return err
	}
	return s.commitSync(ctx, tx, serverID)
}

func (s *Store) UpsertDiscoveredNodes(ctx context.Context, serverID string, items []model.Node) (created, updated int, err error) {
	if len(items) > 100 {
		return 0, 0, errors.New("too many discovered nodes")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	for _, item := range items {
		item.ID = ""
		item.ServerID = serverID
		item.Managed = false
		item.Enabled = true
		item.CreatedAt = now
		item.LastSeenAt = now
		item.Source = strings.TrimSpace(item.Source)
		if item.Source == "" || len(item.Source) > 512 {
			return 0, 0, errors.New("discovered node source is invalid")
		}
		if err := item.Validate(); err != nil {
			return 0, 0, fmt.Errorf("invalid discovered node on port %d: %w", item.ListenPort, err)
		}
		var forwardConflict int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM forwards WHERE ingress_server_id=? AND listen_port=?`, serverID, item.ListenPort).Scan(&forwardConflict); err != nil {
			return 0, 0, err
		}
		if forwardConflict > 0 {
			continue
		}
		var existingID, createdAt string
		var existingManaged bool
		err := tx.QueryRowContext(ctx, `SELECT id,managed,created_at FROM nodes WHERE server_id=? AND listen_port=?`, serverID, item.ListenPort).
			Scan(&existingID, &existingManaged, &createdAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, 0, err
		}
		if existingManaged {
			continue
		}
		if errors.Is(err, sql.ErrNoRows) {
			item.ID, err = randomID("node")
			if err != nil {
				return 0, 0, err
			}
			createdAt = now.Format(time.RFC3339Nano)
		} else {
			item.ID = existingID
			item.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		}
		data, err := json.Marshal(item)
		if err != nil {
			return 0, 0, err
		}
		sealed, err := s.vault.Seal(data, "node:"+item.ID)
		if err != nil {
			return 0, 0, err
		}
		profile := discoveredProfile(item)
		if existingID == "" {
			_, err = tx.ExecContext(ctx, `INSERT INTO nodes(id,server_id,name,protocol,listen_port,enabled,managed,source,last_seen_at,profile,sealed_spec,created_at)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, item.ID, serverID, item.Name, string(item.Protocol), item.ListenPort, true, false,
				item.Source, now.Format(time.RFC3339Nano), profile, sealed, createdAt)
			if err != nil {
				return 0, 0, err
			}
			created++
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE nodes SET name=?,protocol=?,enabled=1,source=?,last_seen_at=?,profile=?,sealed_spec=?
				WHERE id=? AND managed=0`, item.Name, string(item.Protocol), item.Source, now.Format(time.RFC3339Nano), profile, sealed, item.ID)
			if err != nil {
				return 0, 0, err
			}
			updated++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return created, updated, nil
}

func discoveredProfile(node model.Node) string {
	switch node.Protocol {
	case model.ProtocolReality:
		flow := node.Reality.Flow
		if flow == "" {
			flow = "standard"
		}
		return "外部 · REALITY · " + flow
	case model.ProtocolShadowsocks:
		return "外部 · " + node.SS.Method
	case model.ProtocolSnell:
		return "外部 · Snell v" + strconv.Itoa(node.Snell.Version)
	default:
		return "外部节点"
	}
}

func repairLegacyDiscoveredProfile(profile string) string {
	switch {
	case profile == legacyExternalNodeProfile:
		return "外部节点"
	case strings.HasPrefix(profile, legacyRealityPrefix):
		return "外部 · REALITY · " + strings.TrimPrefix(profile, legacyRealityPrefix)
	case strings.HasPrefix(profile, legacyExternalPrefix):
		return "外部 · " + strings.TrimPrefix(profile, legacyExternalPrefix)
	default:
		return profile
	}
}

func (s *Store) repairLegacyDiscoveredProfiles(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT id,profile FROM nodes WHERE managed=0`)
	if err != nil {
		return err
	}
	type repair struct {
		id      string
		profile string
	}
	var repairs []repair
	for rows.Next() {
		var item repair
		if err := rows.Scan(&item.id, &item.profile); err != nil {
			rows.Close()
			return err
		}
		fixed := repairLegacyDiscoveredProfile(item.profile)
		if fixed != item.profile {
			item.profile = fixed
			repairs = append(repairs, item)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range repairs {
		if _, err := tx.ExecContext(ctx, `UPDATE nodes SET profile=? WHERE id=? AND managed=0`, item.profile, item.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) openNode(id, sealed string) (model.Node, error) {
	data, err := s.vault.Open(sealed, "node:"+id)
	if err != nil {
		return model.Node{}, err
	}
	var node model.Node
	if err := json.Unmarshal(data, &node); err != nil {
		return model.Node{}, err
	}
	return node, nil
}
