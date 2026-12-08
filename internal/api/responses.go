package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/store"
)

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListJobs(r.Context(), 100)
	if err != nil {
		s.internalError(w, err)
		return
	}
	for index := range items {
		items[index].Result = publicJobResult(items[index].Type, items[index].State, items[index].Result)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func publicJobResult(jobType, state, result string) string {
	switch jobType {
	case "sync":
		return publicConfigResult(state, result)
	case model.CoreSingBox.JobType(), model.CoreRealm.JobType(), agentproto.AgentUpdateJob:
		return publicUpdateResult(jobType, state, result)
	case "probe":
		return publicProbeResult(state, result)
	default:
		if state != "failed" {
			return ""
		}
		encoded, _ := json.Marshal(map[string]string{"message": "任务执行失败，请检查该服务器的 Agent 日志。"})
		return string(encoded)
	}
}

func publicProbeResult(state, result string) string {
	switch state {
	case "failed":
		encoded, _ := json.Marshal(map[string]string{"message": "即时探测失败，请检查该服务器的 Agent 日志。"})
		return string(encoded)
	case "succeeded":
		message := "已完成即时探测。"
		var probe model.ForwardProbe
		if json.Unmarshal([]byte(result), &probe) == nil && probe.Validate() == nil {
			switch probe.Status {
			case "stable":
				message = fmt.Sprintf("链路正常 · %.1f ms（%d/%d 成功）", probe.LatencyMS, probe.Successes, probe.Attempts)
			case "degraded":
				message = fmt.Sprintf("链路波动 · %.1f ms，丢包 %.1f%%（%d/%d 成功）", probe.LatencyMS, probe.LossPct, probe.Successes, probe.Attempts)
			case "down":
				message = fmt.Sprintf("目标不可达（%d/%d 成功）", probe.Successes, probe.Attempts)
			case "unsupported":
				message = "仅 UDP 规则不支持 TCP 探测。"
			}
		}
		encoded, _ := json.Marshal(map[string]string{"message": message})
		return string(encoded)
	default:
		return ""
	}
}

func (s *Server) internalError(w http.ResponseWriter, err error) {
	s.logger.Error("request failed", "error", err)
	writeError(w, http.StatusInternalServerError, "internal server error")
}

func (s *Server) writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, context.Canceled):
		writeError(w, http.StatusNotFound, "resource not found")
	case errors.Is(err, store.ErrInvalidInput):
		writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), store.ErrInvalidInput.Error()+": "))
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, strings.TrimPrefix(err.Error(), store.ErrConflict.Error()+": "))
	case store.IsConstraintError(err):
		writeError(w, http.StatusConflict, "listen port is already managed on this server")
	case errors.Is(err, store.ErrReadOnly):
		writeError(w, http.StatusConflict, "discovered nodes are read-only and remain managed by their original service")
	case errors.Is(err, store.ErrAgentOffline):
		writeError(w, http.StatusServiceUnavailable, "入口 Agent 当前离线，无法执行即时探测")
	default:
		s.internalError(w, err)
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, destination any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if decoder.Decode(&struct{}{}) == nil {
		return errors.New("request body must contain one JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": message})
}

// writeErrorCode adds a stable code that the console uses to choose its next step.
func writeErrorCode(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": message, "code": code})
}

func secureToken(size int) (string, error) {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
