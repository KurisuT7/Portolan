package configgen

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/KurisuT7/Portolan/internal/model"
)

type PublishedEndpoint struct {
	Address string `json:"address"`
	Port    uint16 `json:"port"`
	Name    string `json:"name"`
}

type ClientExport struct {
	URI       string         `json:"uri,omitempty"`
	SurgeLine string         `json:"surge_line,omitempty"`
	Details   map[string]any `json:"details"`
}

func ExportClient(node model.Node, endpoint PublishedEndpoint) (ClientExport, error) {
	var validateErr error
	if node.Managed {
		validateErr = node.Validate()
	} else {
		validateErr = node.ValidateExternal()
	}
	if validateErr != nil {
		return ClientExport{}, validateErr
	}
	endpoint.Address = model.NormalizeHost(endpoint.Address)
	if !model.ValidHost(endpoint.Address) {
		return ClientExport{}, fmt.Errorf("invalid published address")
	}
	if endpoint.Port == 0 {
		return ClientExport{}, fmt.Errorf("invalid published port")
	}
	endpoint.Name = strings.TrimSpace(endpoint.Name)
	if endpoint.Name == "" || len(endpoint.Name) > 96 || model.ContainsControl(endpoint.Name) {
		return ClientExport{}, fmt.Errorf("invalid published name")
	}
	hostPort := net.JoinHostPort(endpoint.Address, strconv.Itoa(int(endpoint.Port)))
	switch node.Protocol {
	case model.ProtocolReality:
		transport := valueOr(node.Reality.Transport, "tcp")
		query := url.Values{
			"encryption": {"none"},
			"security":   {"reality"},
			"sni":        {node.Reality.ServerName},
			"fp":         {node.Reality.Fingerprint},
			"pbk":        {node.Reality.PublicKey},
			"type":       {transport},
		}
		if len(node.Reality.ShortIDs) > 0 {
			query.Set("sid", node.Reality.ShortIDs[0])
		}
		if node.Reality.Flow != "" {
			query.Set("flow", node.Reality.Flow)
		}
		for key, value := range node.Reality.TransportSettings {
			if !model.AllowedRealityTransportSetting(transport, key) {
				continue
			}
			// Share links use camelCase where sing-box configuration uses snake_case.
			if key == "service_name" {
				key = "serviceName"
			}
			query.Set(key, value)
		}
		uri := &url.URL{Scheme: "vless", User: url.User(node.Reality.UUID), Host: hostPort, RawQuery: query.Encode(), Fragment: endpoint.Name}
		return ClientExport{URI: uri.String(), Details: map[string]any{"protocol": "vless", "reality": true}}, nil
	case model.ProtocolShadowsocks:
		userinfo := base64.RawURLEncoding.EncodeToString([]byte(node.SS.Method + ":" + node.SS.Password))
		// SIP002 forbids Base64 user info for AEAD-2022 methods.
		if strings.HasPrefix(node.SS.Method, "2022-") {
			userinfo = percentEncode(node.SS.Method) + ":" + percentEncode(node.SS.Password)
		}
		details := map[string]any{"protocol": "shadowsocks", "method": node.SS.Method}
		query := ""
		if stls := node.ShadowTLS; stls != nil {
			// SIP002 carries the plugin and its SIP003 options in one parameter.
			query = "/?plugin=" + percentEncode("shadow-tls;host="+escapeSIP003Option(stls.HandshakeServer)+";password="+escapeSIP003Option(stls.Password)+";version=3")
			details["shadow_tls"] = true
		}
		return ClientExport{
			URI:       "ss://" + userinfo + "@" + hostPort + query + "#" + url.PathEscape(endpoint.Name),
			SurgeLine: surgeShadowsocksLine(node, endpoint),
			Details:   details,
		}, nil
	case model.ProtocolSnell:
		details := map[string]any{"protocol": "snell", "version": node.Snell.Version}
		if (node.Snell.Version == 4 || node.Snell.Version == 5) && node.Snell.ObfsMode == "http" {
			details["obfs"] = "http"
		}
		if node.Snell.Version == 6 && node.Snell.Mode != "" && node.Snell.Mode != "default" {
			details["mode"] = node.Snell.Mode
		}
		if node.ShadowTLS != nil {
			details["shadow_tls"] = true
		}
		return ClientExport{SurgeLine: surgeSnellLine(node, endpoint), Details: details}, nil
	}
	return ClientExport{}, fmt.Errorf("unsupported protocol %q", node.Protocol)
}

// surgeShadowsocksMethods are the Shadowsocks methods Surge implements.
var surgeShadowsocksMethods = []string{
	"2022-blake3-aes-128-gcm", "2022-blake3-aes-256-gcm",
	"aes-128-gcm", "aes-192-gcm", "aes-256-gcm", "chacha20-ietf-poly1305", "xchacha20-ietf-poly1305", "none",
}

// surgeShadowsocksLine is empty when Surge cannot express the node. The
// password is quoted because Base64 keys contain '=', '+' and '/'.
func surgeShadowsocksLine(node model.Node, endpoint PublishedEndpoint) string {
	if !slices.Contains(surgeShadowsocksMethods, node.SS.Method) ||
		unsafeSurgeName(endpoint.Name) ||
		unsafeSurgeUnquotedValue(endpoint.Address) ||
		strings.Contains(node.SS.Password, `"`) ||
		model.ContainsControl(node.SS.Password) {
		return ""
	}
	if node.ShadowTLS != nil && (unsafeSurgeUnquotedValue(node.ShadowTLS.Password) || unsafeSurgeUnquotedValue(node.ShadowTLS.HandshakeServer)) {
		return ""
	}
	// The protocol inbound serves UDP on the node port, also behind ShadowTLS.
	line := fmt.Sprintf(`%s = ss, %s, %d, encrypt-method=%s, password="%s", udp-relay=true`,
		endpoint.Name, endpoint.Address, endpoint.Port, node.SS.Method, node.SS.Password)
	if stls := node.ShadowTLS; stls != nil {
		line += surgeShadowTLS(*stls)
	}
	return line
}

func surgeSnellLine(node model.Node, endpoint PublishedEndpoint) string {
	if unsafeSurgeName(endpoint.Name) || unsafeSurgeUnquotedValue(endpoint.Address) || unsafeSurgeUnquotedValue(node.Snell.PSK) {
		return ""
	}
	if node.ShadowTLS != nil && (unsafeSurgeUnquotedValue(node.ShadowTLS.Password) || unsafeSurgeUnquotedValue(node.ShadowTLS.HandshakeServer)) {
		return ""
	}
	line := fmt.Sprintf("%s = snell, %s, %d, psk=%s, version=%d", endpoint.Name, endpoint.Address, endpoint.Port, node.Snell.PSK, node.Snell.Version)
	if (node.Snell.Version == 4 || node.Snell.Version == 5) && node.Snell.ObfsMode == "http" {
		line += ", obfs=http"
	}
	if node.Snell.Version == 6 && node.Snell.Mode != "" && node.Snell.Mode != "default" {
		line += ", mode=" + node.Snell.Mode
	}
	if stls := node.ShadowTLS; stls != nil {
		line += surgeShadowTLS(*stls)
	}
	return line
}

func surgeShadowTLS(stls model.ShadowTLSSpec) string {
	return fmt.Sprintf(", shadow-tls-password=%s, shadow-tls-sni=%s, shadow-tls-version=3", stls.Password, stls.HandshakeServer)
}

// escapeSIP003Option escapes characters that delimit SIP003 plugin options.
func escapeSIP003Option(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, ";", `\;`)
	s = strings.ReplaceAll(s, "=", `\=`)
	return s
}

func unsafeSurgeName(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	for _, r := range value {
		if r == '=' || r == ',' || unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

func unsafeSurgeUnquotedValue(value string) bool {
	if value == "" {
		return true
	}
	for _, r := range value {
		if r == ',' || r == '"' || r == '\'' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// percentEncode escapes every byte outside the RFC 3986 unreserved set.
func percentEncode(value string) string {
	var encoded strings.Builder
	for index := 0; index < len(value); index++ {
		c := value[index]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			encoded.WriteByte(c)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", c)
		}
	}
	return encoded.String()
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
