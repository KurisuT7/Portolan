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
	"unicode"

	"github.com/KurisuT7/Portolan/internal/store"
)

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListJobs(r.Context(), 100)
	if err != nil {
		s.internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) internalError(w http.ResponseWriter, err error) {
	s.logger.Error("request failed", "error", err)
	writeErrorCode(w, http.StatusInternalServerError, "internal_error", "面板内部错误，请稍后重试")
}

func (s *Server) writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, context.Canceled):
		writeErrorCode(w, http.StatusNotFound, "not_found", "未找到对应资源")
	case errors.Is(err, store.ErrInvalidInput):
		raw := strings.TrimPrefix(err.Error(), store.ErrInvalidInput.Error()+": ")
		message, details := localizedStoreMessage(raw, "请求参数无效，请检查后重试")
		writeErrorCode(w, http.StatusBadRequest, "invalid_input", message, details)
	case errors.Is(err, store.ErrConflict):
		raw := strings.TrimPrefix(err.Error(), store.ErrConflict.Error()+": ")
		message, details := localizedStoreMessage(raw, "资源状态冲突，请刷新后重试")
		writeErrorCode(w, http.StatusConflict, "conflict", message, details)
	case store.IsConstraintError(err):
		writeErrorCode(w, http.StatusConflict, "port_conflict", "监听端口已被这台服务器上的其他节点或转发占用")
	case errors.Is(err, store.ErrReadOnly):
		writeErrorCode(w, http.StatusConflict, "read_only_node", "自动发现的节点为只读，仍由原服务管理")
	case errors.Is(err, store.ErrAgentOffline):
		writeErrorCode(w, http.StatusServiceUnavailable, "agent_offline", "入口 Agent 当前离线，无法执行即时探测")
	default:
		s.internalError(w, err)
	}
}

func containsHan(text string) bool {
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// localizedStoreMessage keeps contextual Chinese store messages while moving
// raw English model validation text into details behind a Chinese fallback.
func localizedStoreMessage(raw, fallback string) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback, ""
	}
	if prefix, tail, ok := strings.Cut(raw, "个节点："); ok && strings.HasPrefix(prefix, "第 ") {
		if containsHan(tail) {
			return raw, ""
		}
		return prefix + "个节点：参数无效，请检查后重试", strings.TrimSpace(tail)
	}
	if containsHan(raw) {
		return raw, ""
	}
	return fallback, raw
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

func writeDecodeError(w http.ResponseWriter, err error) {
	details := ""
	if err != nil {
		details = err.Error()
	}
	writeErrorCode(w, http.StatusBadRequest, "invalid_json", "请求格式无效，请刷新页面后重试", details)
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
func writeErrorCode(w http.ResponseWriter, status int, code, message string, details ...string) {
	payload := map[string]any{"error": message, "code": code}
	if len(details) > 0 {
		if trimmed := strings.TrimSpace(details[0]); trimmed != "" {
			payload["details"] = trimmed
		}
	}
	writeJSON(w, status, payload)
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
