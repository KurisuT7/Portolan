package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
)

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
	servers := []string{previous.IngressServerID}
	if forward.IngressServerID != previous.IngressServerID {
		if _, err := tx.ExecContext(ctx, `UPDATE traffic_refs SET server_id=? WHERE kind=? AND ref_id=?`,
			forward.IngressServerID, TrafficForward, id); err != nil {
			return model.Forward{}, err
		}
		servers = append(servers, forward.IngressServerID)
	}
	for _, serverID := range servers {
		if err := s.enqueueSyncTx(ctx, tx, serverID); err != nil {
			return model.Forward{}, err
		}
	}
	return forward, s.commitAndNotify(tx, servers)
}

func (s *Store) GetForward(ctx context.Context, id string) (model.Forward, error) {
	return s.getForwardFrom(ctx, s.readDB, id)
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
	servicePort := forward.ServicePort()
	if forward.TargetNodeID != "" {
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
	used, err := portOccupied(ctx, tx, forward.IngressServerID, forward.ListenPort, "", excludingID)
	if err != nil {
		return err
	}
	if used {
		return fmt.Errorf("%w: 入口端口 %d 已被节点或转发占用", ErrConflict, forward.ListenPort)
	}
	return nil
}

func portOccupied(ctx context.Context, db queryer, serverID string, port uint16, excludeNodeID, excludeForwardID string) (bool, error) {
	var used int
	err := db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM nodes WHERE server_id=? AND listen_port=? AND id<>?) +
		(SELECT COUNT(*) FROM forwards WHERE ingress_server_id=? AND listen_port=? AND id<>?)`,
		serverID, port, excludeNodeID, serverID, port, excludeForwardID).Scan(&used)
	if err != nil {
		return false, err
	}
	return used > 0, nil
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
		used, err := portOccupied(ctx, db, serverID, candidate, "", excludingID)
		if err != nil {
			return 0, err
		}
		if !used {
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
	rows, err := s.readDB.QueryContext(ctx, `SELECT spec_json FROM forwards ORDER BY sort_order,created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return readForwards(rows)
}

func (s *Store) ListForwardsForServer(ctx context.Context, serverID string) ([]model.Forward, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT spec_json FROM forwards WHERE ingress_server_id=? ORDER BY sort_order,created_at`, serverID)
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
	if _, err := tx.ExecContext(ctx, `DELETE FROM forwards WHERE id=?`, forwardID); err != nil {
		return err
	}
	if err := deleteTraffic(ctx, tx, TrafficForward, forwardID); err != nil {
		return err
	}
	return s.commitSync(ctx, tx, serverID)
}
