package api

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/KurisuT7/Portolan/internal/cores"
	"github.com/KurisuT7/Portolan/internal/model"
)

func (s *Server) agentBootstrap(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if !s.validEnrollmentDownload(w, r, token) {
		return
	}
	baseURL := s.externalURL(r)
	if baseURL == "" || s.downloadsDir == "" {
		writeError(w, http.StatusServiceUnavailable, "panel-hosted installation is not configured")
		return
	}
	agentAMD64, err := fileSHA256(filepath.Join(s.downloadsDir, "portolan-agent-linux-amd64"))
	if err != nil {
		s.internalError(w, err)
		return
	}
	agentARM64, err := fileSHA256(filepath.Join(s.downloadsDir, "portolan-agent-linux-arm64"))
	if err != nil {
		s.internalError(w, err)
		return
	}
	targets, err := s.store.CoreTargets(r.Context())
	if err != nil {
		s.internalError(w, err)
		return
	}
	singBox, singBoxReady := targets[model.CoreSingBox]
	realm, realmReady := targets[model.CoreRealm]
	if !singBoxReady || !realmReady {
		writeError(w, http.StatusServiceUnavailable, "面板尚未选择 sing-box 和 Realm 版本")
		return
	}
	downloadBase := baseURL + "/api/v1/agent/downloads/" + token
	script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$(uname -m)" in
  x86_64|amd64) arch=amd64; agent_sha=%[1]s; sing_box_sha=%[3]s; realm_sha=%[5]s ;;
  aarch64|arm64) arch=arm64; agent_sha=%[2]s; sing_box_sha=%[4]s; realm_sha=%[6]s ;;
  *) printf 'portolan bootstrap: unsupported architecture %%s\n' "$(uname -m)" >&2; exit 1 ;;
esac
tmp=$(mktemp /tmp/portolan-bootstrap.XXXXXX)
trap 'rm -f -- "$tmp"' EXIT HUP INT TERM
curl --fail --location --silent --show-error --retry 3 --proto '=https' --tlsv1.2 -o "$tmp" %[7]s
sh "$tmp" --panel %[8]s --token %[9]s \
  --agent-url %[10]s"$arch" --agent-sha256 "$agent_sha" \
  --sing-box-url %[11]s"$arch" --sing-box-sha256 "$sing_box_sha" \
  --realm-url %[12]s"$arch" --realm-sha256 "$realm_sha"
`, agentAMD64, agentARM64, singBox.SHA256["amd64"], singBox.SHA256["arm64"], realm.SHA256["amd64"], realm.SHA256["arm64"],
		shellQuote(downloadBase+"/install-agent.sh"), shellQuote(baseURL), shellQuote(token),
		shellQuote(downloadBase+"/portolan-agent-linux-"), shellQuote(downloadBase+"/cores/sing-box/"),
		shellQuote(downloadBase+"/cores/realm/"))
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(script))
}

func (s *Server) agentDownload(w http.ResponseWriter, r *http.Request) {
	if !s.validEnrollmentDownload(w, r, r.PathValue("token")) {
		return
	}
	if s.downloadsDir == "" {
		writeError(w, http.StatusServiceUnavailable, "panel-hosted installation is not configured")
		return
	}
	name := r.PathValue("name")
	if !allowedAgentDownload(name) {
		writeError(w, http.StatusNotFound, "download is unavailable")
		return
	}
	path := filepath.Join(s.downloadsDir, name)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "download is unavailable")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(archiveWriteTimeout))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeFile(w, r, path)
}

func allowedAgentDownload(name string) bool {
	if name == "install-agent.sh" {
		return true
	}
	arch, ok := strings.CutPrefix(name, "portolan-agent-linux-")
	return ok && slices.Contains(cores.Arches, arch)
}

func (s *Server) validEnrollmentDownload(w http.ResponseWriter, r *http.Request, token string) bool {
	valid, err := s.store.EnrollmentTokenValid(r.Context(), token)
	if err != nil {
		s.internalError(w, err)
		return false
	}
	if !valid {
		writeError(w, http.StatusUnauthorized, "invalid or expired enrollment token")
		return false
	}
	return true
}

func (s *Server) externalURL(r *http.Request) string {
	if s.publicURL != "" {
		if validated, err := validatePublicURL(s.publicURL); err == nil {
			return validated
		}
		return ""
	}
	host := strings.TrimSpace(r.Host)
	if !validHostPort(host) {
		return ""
	}
	return s.forwardedProto(r) + "://" + host
}

func (s *Server) forwardedProto(r *http.Request) string {
	address, err := netip.ParseAddr(remoteIP(r))
	if err != nil || !s.trustedProxy(address) {
		return "https"
	}
	for _, header := range r.Header.Values("X-Forwarded-Proto") {
		for _, hop := range strings.Split(header, ",") {
			hop = strings.TrimSpace(hop)
			if hop == "" {
				continue
			}
			if hop == "http" || hop == "https" {
				return hop
			}
			return "https"
		}
	}
	return "https"
}

func validatePublicURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsAny(trimmed, "?#") {
		return "", errors.New("public URL must not include a query or fragment")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid public URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("public URL must use http or https scheme")
	}
	if parsed.User != nil || parsed.Opaque != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("public URL must be an origin without userinfo, query, or fragment")
	}
	if strings.TrimRight(parsed.Path, "/") != "" {
		return "", errors.New("public URL must not include a path")
	}
	if !validHostPort(parsed.Host) {
		return "", errors.New("public URL has an invalid host")
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

func validHostPort(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n/?#@\\") {
		return false
	}
	parsed, err := url.Parse("https://" + raw)
	if err != nil || parsed.Host != raw || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	var host, port string
	if strings.HasPrefix(raw, "[") {
		if strings.HasSuffix(raw, "]") {
			host = raw[1 : len(raw)-1]
		} else {
			host, port, err = net.SplitHostPort(raw)
			if err != nil || !isValidPort(port) {
				return false
			}
		}
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.Is6() && addr.Zone() == ""
	}
	if strings.Contains(raw, ":") {
		host, port, err = net.SplitHostPort(raw)
		if err != nil || !isValidPort(port) {
			return false
		}
	} else {
		host = raw
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Is4() && addr.Zone() == ""
	}
	return isValidHostname(host)
}

func isValidPort(port string) bool {
	if port == "" || port[0] == '0' {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	value, err := strconv.Atoi(port)
	return err == nil && value >= 1 && value <= 65535
}

func isValidHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" {
		return false
	}
	labels := strings.Split(trimmed, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if !isASCIIAlnum(label[0]) || !isASCIIAlnum(label[len(label)-1]) {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !isASCIIAlnum(c) && c != '-' {
				return false
			}
		}
	}
	last := labels[len(labels)-1]
	allDigits := true
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			allDigits = false
			break
		}
	}
	return !allDigits
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}
