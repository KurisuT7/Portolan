package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
)

const maxForwardChainDepth = 16

func (s *Store) CreateForward(ctx context.Context, forward model.Forward) (model.Forward, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Forward{}, err
	}
	defer tx.Rollback()
	if forward.ID == "" {
		forward.ID, err = randomID("fwd")
		if err != nil {
			return model.Forward{}, err
		}
	}
	forward.CreatedAt = time.Now().UTC()
	forward.UpdatedAt = forward.CreatedAt
	if err := s.prepareForward(ctx, tx, &forward, ""); err != nil {
		return model.Forward{}, err
	}
	data, err := json.Marshal(forward)
	if err != nil {
		return model.Forward{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO forwards(id,ingress_server_id,name,listen_port,engine,spec_json,created_at,sort_order)
		VALUES(?,?,?,?,?,?,?,`+nextSortOrder("forwards")+`)`, forward.ID, forward.IngressServerID, forward.Name, forward.ListenPort, string(forward.Engine), data,
		forward.CreatedAt.Format(time.RFC3339Nano))
	if err != nil {
		return model.Forward{}, err
	}
	return forward, s.commitSync(ctx, tx, forward.IngressServerID)
}

// UpdateForward replaces a rule without changing its identity. Moving an ingress
// schedules both removal from the old server and application on the new server
// in the same transaction. No remote service is touched by this method.
func (s *Store) UpdateForward(ctx context.Context, id string, forward model.Forward) (model.Forward, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Forward{}, err
	}
	defer tx.Rollback()
	previous, err := s.getForwardFrom(ctx, tx, id)
	if err != nil {
		return model.Forward{}, err
	}
	forward.ID, forward.CreatedAt, forward.UpdatedAt = previous.ID, previous.CreatedAt, previous.UpdatedAt
	if err := s.prepareForward(ctx, tx, &forward, id); err != nil {
		return model.Forward{}, err
	}
	before, err := json.Marshal(previous)
	if err != nil {
		return model.Forward{}, err
	}
	after, err := json.Marshal(forward)
	if err != nil {
		return model.Forward{}, err
	}
	if bytes.Equal(before, after) {
		return previous, tx.Commit()
	}
	forward.UpdatedAt = time.Now().UTC()
	after, err = json.Marshal(forward)
	if err != nil {
		return model.Forward{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE forwards SET ingress_server_id=?,name=?,listen_port=?,engine=?,spec_json=? WHERE id=?`,
		forward.IngressServerID, forward.Name, forward.ListenPort, string(forward.Engine), after, id); err != nil {
		return model.Forward{}, err
	}
	var rerouted []string
	if forward.ListenPort != previous.ListenPort || forward.IngressServerID != previous.IngressServerID {
		rerouted, err = s.rerouteTargetForwardsTx(ctx, tx, id)
		if err != nil {
			return model.Forward{}, err
		}
	}
	servers := append([]string(nil), rerouted...)
	for _, serverID := range []string{previous.IngressServerID, forward.IngressServerID} {
		if slices.Contains(servers, serverID) {
			continue
		}
		if err := s.enqueueSyncTx(ctx, tx, serverID); err != nil {
			return model.Forward{}, err
		}
		servers = append(servers, serverID)
	}
	return forward, s.commitAndNotify(tx, servers)
}

func (s *Store) GetForward(ctx context.Context, id string) (model.Forward, error) {
	return s.getForwardFrom(ctx, s.db, id)
}

func (s *Store) getForwardFrom(ctx context.Context, db queryer, id string) (model.Forward, error) {
	var data []byte
	if err := db.QueryRowContext(ctx, `SELECT spec_json FROM forwards WHERE id=?`, id).Scan(&data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Forward{}, ErrNotFound
		}
		return model.Forward{}, err
	}
	var forward model.Forward
	if err := json.Unmarshal(data, &forward); err != nil {
		return model.Forward{}, err
	}
	return forward, nil
}

// Resolve targets and reserve ports under the mutation transaction. A target
// node may be external; selecting it does not grant ownership of its service.
// A server or node target names a host port on the target server, and the
// ingress dials the port that reaches it through the target's NAT mappings.
func (s *Store) prepareForward(ctx context.Context, tx *sql.Tx, forward *model.Forward, excludingID string) error {
	ingress, err := s.getServerFrom(ctx, tx, forward.IngressServerID)
	if err != nil {
		return err
	}
	if forward.TargetNodeID != "" && forward.TargetForwardID != "" {
		return fmt.Errorf("%w: 转发目标不能同时指定节点和转发", ErrInvalidInput)
	}
	servicePort := forward.ServicePort()
	if forward.TargetForwardID != "" {
		if forward.TargetForwardID == forward.ID || (excludingID != "" && forward.TargetForwardID == excludingID) {
			return fmt.Errorf("%w: 转发不能指向自身", ErrConflict)
		}
		targetForward, err := s.getForwardFrom(ctx, tx, forward.TargetForwardID)
		if err != nil {
			return err
		}
		if err := s.checkForwardChainTx(ctx, tx, forward.ID, excludingID, targetForward); err != nil {
			return err
		}
		forward.TargetServerID = targetForward.IngressServerID
		servicePort = targetForward.ListenPort
	} else if forward.TargetNodeID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT server_id,listen_port FROM nodes WHERE id=?`, forward.TargetNodeID).
			Scan(&forward.TargetServerID, &servicePort); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
	}
	forward.TargetServerPort = 0
	if forward.TargetServerID != "" {
		target, err := s.getServerFrom(ctx, tx, forward.TargetServerID)
		if err != nil {
			return err
		}
		forward.TargetHost = model.SelectServerTargetAddress(ingress, target)
		if forward.TargetHost == "" {
			return fmt.Errorf("%w: 目标服务器尚未识别到可用地址", ErrConflict)
		}
		targetPort, mapped := target.PublicPort(forward.TargetHost, servicePort)
		if !mapped && servicePort != 0 {
			return fmt.Errorf("%w: 目标端口 %d 不在 %s 的端口映射内（%s）", ErrInvalidInput, servicePort, target.Name, target.HostPortRanges())
		}
		forward.TargetPort, forward.TargetServerPort = targetPort, servicePort
	}
	forward.TargetHost = model.NormalizeHost(forward.TargetHost)
	if forward.ListenPort == 0 {
		port, err := availablePortFrom(ctx, tx, ingress, excludingID)
		if err != nil {
			return err
		}
		forward.ListenPort = port
	} else if !ingress.MapsHostPort(forward.ListenPort) {
		return fmt.Errorf("%w: 入口端口 %d 不在 %s 的端口映射内（%s）", ErrInvalidInput, forward.ListenPort, ingress.Name, ingress.HostPortRanges())
	}
	if err := forward.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	var used int
	if err := tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM nodes WHERE server_id=? AND listen_port=?) +
		(SELECT COUNT(*) FROM forwards WHERE ingress_server_id=? AND listen_port=? AND id<>?)`,
		forward.IngressServerID, forward.ListenPort, forward.IngressServerID, forward.ListenPort, excludingID).Scan(&used); err != nil {
		return err
	}
	if used > 0 {
		return fmt.Errorf("%w: 入口端口 %d 已被节点或转发占用", ErrConflict, forward.ListenPort)
	}
	return nil
}

// checkForwardChainTx walks downstream from next to reject circular references
// (including legacy server+port hops) and chains deeper than maxForwardChainDepth.
func (s *Store) checkForwardChainTx(ctx context.Context, tx *sql.Tx, selfID, excludingID string, next model.Forward) error {
	rows, err := tx.QueryContext(ctx, `SELECT spec_json FROM forwards`)
	if err != nil {
		return err
	}
	all, err := readForwards(rows)
	rows.Close()
	if err != nil {
		return err
	}
	byID := make(map[string]model.Forward, len(all))
	for _, item := range all {
		byID[item.ID] = item
	}
	visited := make(map[string]bool)
	if selfID != "" {
		visited[selfID] = true
	}
	if excludingID != "" {
		visited[excludingID] = true
	}
	current := next
	for depth := 1; ; depth++ {
		if visited[current.ID] {
			return fmt.Errorf("%w: 转发链存在环路，无法保存", ErrConflict)
		}
		if depth >= maxForwardChainDepth {
			return fmt.Errorf("%w: 转发链不能超过 %d 跳", ErrInvalidInput, maxForwardChainDepth)
		}
		visited[current.ID] = true
		var downstream model.Forward
		var ok bool
		if current.TargetForwardID != "" {
			downstream, ok = byID[current.TargetForwardID]
		} else if current.TargetNodeID == "" && current.TargetServerID != "" {
			port := current.ServicePort()
			for _, candidate := range all {
				if candidate.ID != current.ID && candidate.IngressServerID == current.TargetServerID && candidate.ListenPort == port {
					downstream, ok = candidate, true
					break
				}
			}
		}
		if !ok {
			return nil
		}
		current = downstream
	}
}

// availablePortFrom only considers the control-plane inventory. Real service
// activation remains authoritative for conflicts with independently owned apps.
// A NAT server gets the first free host port in its mappings; other servers a
// random high port.
func availablePortFrom(ctx context.Context, db queryer, server model.Server, excludingID string) (uint16, error) {
	if server.NAT() {
		return firstMappedPort(ctx, db, server, excludingID)
	}
	serverID := server.ID
	for attempt := 0; attempt < 256; attempt++ {
		buffer := make([]byte, 2)
		if _, err := rand.Read(buffer); err != nil {
			return 0, err
		}
		candidate := uint16(20000 + (uint32(buffer[0])<<8|uint32(buffer[1]))%40001)
		var used int
		err := db.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM nodes WHERE server_id=? AND listen_port=?) +
			(SELECT COUNT(*) FROM forwards WHERE ingress_server_id=? AND listen_port=? AND id<>?)`,
			serverID, candidate, serverID, candidate, excludingID).Scan(&used)
		if err != nil {
			return 0, err
		}
		if used == 0 {
			return candidate, nil
		}
	}
	return 0, errors.New("could not allocate an unused high port")
}

func firstMappedPort(ctx context.Context, db queryer, server model.Server, excludingID string) (uint16, error) {
	rows, err := db.QueryContext(ctx, `SELECT listen_port FROM nodes WHERE server_id=?
		UNION SELECT listen_port FROM forwards WHERE ingress_server_id=? AND id<>?`, server.ID, server.ID, excludingID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	used := map[uint16]bool{}
	for rows.Next() {
		var port uint16
		if err := rows.Scan(&port); err != nil {
			return 0, err
		}
		used[port] = true
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, mapping := range server.NATPorts {
		for offset := range mapping.Count {
			if port := mapping.Host + offset; !used[port] {
				return port, nil
			}
		}
	}
	return 0, fmt.Errorf("%w: %s 端口映射内的端口（%s）都已被占用", ErrConflict, server.Name, server.HostPortRanges())
}

func (s *Store) ListForwards(ctx context.Context) ([]model.Forward, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT spec_json FROM forwards ORDER BY sort_order,created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return readForwards(rows)
}

func (s *Store) ListForwardsForServer(ctx context.Context, serverID string) ([]model.Forward, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT spec_json FROM forwards WHERE ingress_server_id=? ORDER BY sort_order,created_at`, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return readForwards(rows)
}

func readForwards(rows *sql.Rows) ([]model.Forward, error) {
	forwards := []model.Forward{}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var forward model.Forward
		if err := json.Unmarshal(data, &forward); err != nil {
			return nil, err
		}
		forwards = append(forwards, forward)
	}
	return forwards, rows.Err()
}

func (s *Store) DeleteForward(ctx context.Context, forwardID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var serverID string
	if err := tx.QueryRowContext(ctx, `SELECT ingress_server_id FROM forwards WHERE id=?`, forwardID).Scan(&serverID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	dependents, err := forwardNames(ctx, tx, `SELECT name FROM forwards WHERE id<>? AND json_extract(spec_json,'$.target_forward_id')=? ORDER BY name`, forwardID, forwardID)
	if err != nil {
		return err
	}
	if len(dependents) > 0 {
		return fmt.Errorf("%w: 仍有 %d 条转发指向这条转发（%s），请先修改或删除这些转发", ErrConflict, len(dependents), strings.Join(dependents, "、"))
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM forwards WHERE id=?`, forwardID); err != nil {
		return err
	}
	if err := deleteTraffic(ctx, tx, TrafficForward, forwardID); err != nil {
		return err
	}
	return s.commitSync(ctx, tx, serverID)
}
