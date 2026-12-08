package configgen

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/KurisuT7/Portolan/internal/model"
)

type PublishedEndpoint struct {
	Address string `json:"address"`
	Port    uint16 `json:"port"`
	Name    string `json:"name"`
}

type ExportFormat string

const (
	ExportFormatClash   ExportFormat = "clash"
	ExportFormatSingBox ExportFormat = "singbox"
	ExportFormatSurge   ExportFormat = "surge"
	ExportFormatURI     ExportFormat = "uri"
)

func (f ExportFormat) Valid() bool {
	switch f {
	case ExportFormatClash, ExportFormatSingBox, ExportFormatSurge, ExportFormatURI:
		return true
	default:
		return false
	}
}

func (f ExportFormat) Metadata() (filename, mimeType string) {
	switch f {
	case ExportFormatClash:
		return "portolan-clash.yaml", "text/yaml; charset=utf-8"
	case ExportFormatSingBox:
		return "portolan-singbox.json", "application/json; charset=utf-8"
	case ExportFormatSurge:
		return "portolan-surge.conf", "text/plain; charset=utf-8"
	case ExportFormatURI:
		return "portolan-uris.txt", "text/plain; charset=utf-8"
	default:
		return "portolan-export.txt", "text/plain; charset=utf-8"
	}
}

type ClientExport struct {
	URI         string         `json:"uri,omitempty"`
	SurgeLine   string         `json:"surge_line,omitempty"`
	ClashYAML   string         `json:"clash_yaml,omitempty"`
	SingBoxJSON string         `json:"singbox_json,omitempty"`
	Details     map[string]any `json:"details"`
}

type ExportItem struct {
	Node     model.Node
	Endpoint PublishedEndpoint
}

type SkippedExport struct {
	NodeID   string         `json:"node_id"`
	Name     string         `json:"name"`
	Protocol model.Protocol `json:"protocol"`
	Reason   string         `json:"reason"`
}

type BatchExport struct {
	Format   ExportFormat    `json:"format"`
	Filename string          `json:"filename"`
	MimeType string          `json:"mime_type"`
	Content  string          `json:"content"`
	Exported int             `json:"exported"`
	Skipped  []SkippedExport `json:"skipped"`
}

func ExportClient(node model.Node, endpoint PublishedEndpoint) (ClientExport, error) {
	if err := node.Validate(); err != nil {
		return ClientExport{}, err
	}
	hostPort := net.JoinHostPort(endpoint.Address, strconv.Itoa(int(endpoint.Port)))
	switch node.Protocol {
	case model.ProtocolReality:
		query := url.Values{
			"encryption": {"none"},
			"security":   {"reality"},
			"sni":        {node.Reality.ServerName},
			"fp":         {node.Reality.Fingerprint},
			"pbk":        {node.Reality.PublicKey},
			"sid":        {node.Reality.ShortIDs[0]},
			"type":       {valueOr(node.Reality.Transport, "tcp")},
		}
		if node.Reality.Flow != "" {
			query.Set("flow", node.Reality.Flow)
		}
		for key, value := range node.Reality.TransportSettings {
			// Share links use camelCase where sing-box configuration uses snake_case.
			if key == "service_name" {
				key = "serviceName"
			}
			query.Set(key, value)
		}
		uri := &url.URL{Scheme: "vless", User: url.User(node.Reality.UUID), Host: hostPort, RawQuery: query.Encode(), Fragment: endpoint.Name}
		singBoxJSON, err := singBoxClientJSON(singBoxRealityOutbounds(node, endpoint, endpoint.Name))
		if err != nil {
			return ClientExport{}, err
		}
		return ClientExport{
			URI:         uri.String(),
			ClashYAML:   clashRealityEntry(node, endpoint, endpoint.Name),
			SingBoxJSON: singBoxJSON,
			Details:     map[string]any{"protocol": "vless", "reality": true},
		}, nil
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
			query = "/?plugin=" + percentEncode("shadow-tls;host="+stls.HandshakeServer+";password="+stls.Password+";version=3")
			details["shadow_tls"] = true
		}
		singBoxJSON, err := singBoxClientJSON(singBoxShadowsocksOutbounds(node, endpoint, endpoint.Name, endpoint.Name+"-shadowtls"))
		if err != nil {
			return ClientExport{}, err
		}
		return ClientExport{
			URI:         "ss://" + userinfo + "@" + hostPort + query + "#" + url.PathEscape(endpoint.Name),
			SurgeLine:   surgeShadowsocksLine(node, endpoint),
			ClashYAML:   clashShadowsocksEntry(node, endpoint, endpoint.Name),
			SingBoxJSON: singBoxJSON,
			Details:     details,
		}, nil
	case model.ProtocolSnell:
		line := fmt.Sprintf("%s = snell, %s, %d, psk=%s, version=%d", endpoint.Name, endpoint.Address, endpoint.Port, node.Snell.PSK, node.Snell.Version)
		details := map[string]any{"protocol": "snell", "version": node.Snell.Version}
		if node.Snell.Version == 5 && node.Snell.ObfsMode == "http" {
			line += ", obfs=http"
			details["obfs"] = "http"
		}
		if node.Snell.Version == 6 && node.Snell.Mode != "" && node.Snell.Mode != "default" {
			line += ", mode=" + node.Snell.Mode
			details["mode"] = node.Snell.Mode
		}
		if stls := node.ShadowTLS; stls != nil {
			line += surgeShadowTLS(*stls)
			details["shadow_tls"] = true
		}
		return ClientExport{SurgeLine: line, Details: details}, nil
	}
	return ClientExport{}, fmt.Errorf("unsupported protocol %q", node.Protocol)
}

func ExportBatch(format ExportFormat, items []ExportItem) (BatchExport, error) {
	if !format.Valid() {
		return BatchExport{}, fmt.Errorf("unsupported export format %q", format)
	}
	filename, mimeType := format.Metadata()
	result := BatchExport{
		Format:   format,
		Filename: filename,
		MimeType: mimeType,
		Skipped:  []SkippedExport{},
	}

	usedNames := map[string]bool{}
	uniqueName := func(base string) string {
		name := base
		for suffix := 2; usedNames[name]; suffix++ {
			name = fmt.Sprintf("%s (%d)", base, suffix)
		}
		usedNames[name] = true
		return name
	}

	var clashEntries []string
	var singBoxOutbounds []map[string]any
	var textLines []string

	for _, item := range items {
		if err := item.Node.Validate(); err != nil {
			result.Skipped = append(result.Skipped, SkippedExport{
				NodeID:   item.Node.ID,
				Name:     item.Endpoint.Name,
				Protocol: item.Node.Protocol,
				Reason:   err.Error(),
			})
			continue
		}
		switch format {
		case ExportFormatClash:
			switch item.Node.Protocol {
			case model.ProtocolReality:
				clashEntries = append(clashEntries, clashRealityEntry(item.Node, item.Endpoint, uniqueName(item.Endpoint.Name)))
				result.Exported++
			case model.ProtocolShadowsocks:
				clashEntries = append(clashEntries, clashShadowsocksEntry(item.Node, item.Endpoint, uniqueName(item.Endpoint.Name)))
				result.Exported++
			case model.ProtocolSnell:
				result.Skipped = append(result.Skipped, SkippedExport{
					NodeID:   item.Node.ID,
					Name:     item.Endpoint.Name,
					Protocol: item.Node.Protocol,
					Reason:   fmt.Sprintf("Clash / Mihomo 不支持 Snell v%d 节点", item.Node.Snell.Version),
				})
			default:
				result.Skipped = append(result.Skipped, SkippedExport{
					NodeID:   item.Node.ID,
					Name:     item.Endpoint.Name,
					Protocol: item.Node.Protocol,
					Reason:   fmt.Sprintf("Clash / Mihomo 不支持协议 %s", item.Node.Protocol),
				})
			}
		case ExportFormatSingBox:
			switch item.Node.Protocol {
			case model.ProtocolReality:
				tag := uniqueName(item.Endpoint.Name)
				singBoxOutbounds = append(singBoxOutbounds, singBoxRealityOutbounds(item.Node, item.Endpoint, tag)...)
				result.Exported++
			case model.ProtocolShadowsocks:
				tag := uniqueName(item.Endpoint.Name)
				detourTag := ""
				if item.Node.ShadowTLS != nil {
					detourTag = uniqueName(tag + "-shadowtls")
				}
				singBoxOutbounds = append(singBoxOutbounds, singBoxShadowsocksOutbounds(item.Node, item.Endpoint, tag, detourTag)...)
				result.Exported++
			case model.ProtocolSnell:
				result.Skipped = append(result.Skipped, SkippedExport{
					NodeID:   item.Node.ID,
					Name:     item.Endpoint.Name,
					Protocol: item.Node.Protocol,
					Reason:   fmt.Sprintf("sing-box 客户端不支持 Snell v%d 节点", item.Node.Snell.Version),
				})
			default:
				result.Skipped = append(result.Skipped, SkippedExport{
					NodeID:   item.Node.ID,
					Name:     item.Endpoint.Name,
					Protocol: item.Node.Protocol,
					Reason:   fmt.Sprintf("sing-box 客户端不支持协议 %s", item.Node.Protocol),
				})
			}
		case ExportFormatSurge:
			exported, err := ExportClient(item.Node, item.Endpoint)
			if err != nil {
				result.Skipped = append(result.Skipped, SkippedExport{
					NodeID:   item.Node.ID,
					Name:     item.Endpoint.Name,
					Protocol: item.Node.Protocol,
					Reason:   err.Error(),
				})
				continue
			}
			if exported.SurgeLine == "" {
				reason := "Surge 不支持该节点"
				if item.Node.Protocol == model.ProtocolReality {
					reason = "Surge 不支持 VLESS Reality 节点"
				} else if item.Node.Protocol == model.ProtocolShadowsocks && item.Node.SS != nil {
					reason = fmt.Sprintf("Surge 不支持当前 Shadowsocks 配置（%s）", item.Node.SS.Method)
				}
				result.Skipped = append(result.Skipped, SkippedExport{
					NodeID:   item.Node.ID,
					Name:     item.Endpoint.Name,
					Protocol: item.Node.Protocol,
					Reason:   reason,
				})
				continue
			}
			textLines = append(textLines, exported.SurgeLine)
			result.Exported++
		case ExportFormatURI:
			exported, err := ExportClient(item.Node, item.Endpoint)
			if err != nil {
				result.Skipped = append(result.Skipped, SkippedExport{
					NodeID:   item.Node.ID,
					Name:     item.Endpoint.Name,
					Protocol: item.Node.Protocol,
					Reason:   err.Error(),
				})
				continue
			}
			if exported.URI == "" {
				reason := "该节点不支持 URI 分享链接"
				if item.Node.Protocol == model.ProtocolSnell {
					reason = "Snell 节点没有标准 URI 分享链接，请改用 Surge 格式"
				}
				result.Skipped = append(result.Skipped, SkippedExport{
					NodeID:   item.Node.ID,
					Name:     item.Endpoint.Name,
					Protocol: item.Node.Protocol,
					Reason:   reason,
				})
				continue
			}
			textLines = append(textLines, exported.URI)
			result.Exported++
		}
	}

	switch format {
	case ExportFormatClash:
		if len(clashEntries) > 0 {
			var b strings.Builder
			b.WriteString("proxies:\n")
			for index, entry := range clashEntries {
				if index > 0 {
					b.WriteByte('\n')
				}
				for lineIndex, line := range strings.Split(entry, "\n") {
					if lineIndex > 0 {
						b.WriteByte('\n')
					}
					b.WriteString("  ")
					b.WriteString(line)
				}
			}
			result.Content = b.String()
		}
	case ExportFormatSingBox:
		if len(singBoxOutbounds) > 0 {
			encoded, err := singBoxClientJSON(singBoxOutbounds)
			if err != nil {
				return BatchExport{}, err
			}
			result.Content = encoded
		}
	case ExportFormatSurge, ExportFormatURI:
		result.Content = strings.Join(textLines, "\n")
	}

	return result, nil
}

func clashRealityEntry(node model.Node, endpoint PublishedEndpoint, name string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- name: %s\n", yamlQuote(name))
	b.WriteString("  type: vless\n")
	fmt.Fprintf(&b, "  server: %s\n", yamlQuote(endpoint.Address))
	fmt.Fprintf(&b, "  port: %d\n", endpoint.Port)
	fmt.Fprintf(&b, "  uuid: %s\n", yamlQuote(node.Reality.UUID))
	b.WriteString("  udp: true\n")
	b.WriteString("  tls: true\n")
	if node.Reality.Flow != "" {
		fmt.Fprintf(&b, "  flow: %s\n", yamlQuote(node.Reality.Flow))
	}
	fmt.Fprintf(&b, "  servername: %s\n", yamlQuote(node.Reality.ServerName))
	fmt.Fprintf(&b, "  client-fingerprint: %s\n", yamlQuote(node.Reality.Fingerprint))
	b.WriteString("  reality-opts:\n")
	fmt.Fprintf(&b, "    public-key: %s\n", yamlQuote(node.Reality.PublicKey))
	fmt.Fprintf(&b, "    short-id: %s", yamlQuote(node.Reality.ShortIDs[0]))

	transport := valueOr(node.Reality.Transport, "tcp")
	switch transport {
	case "grpc":
		b.WriteString("\n  network: grpc")
		if serviceName := node.Reality.TransportSettings["service_name"]; serviceName != "" {
			b.WriteString("\n  grpc-opts:")
			fmt.Fprintf(&b, "\n    grpc-service-name: %s", yamlQuote(serviceName))
		}
	case "ws", "httpupgrade":
		b.WriteString("\n  network: ws")
		path := node.Reality.TransportSettings["path"]
		host := node.Reality.TransportSettings["host"]
		if path != "" || host != "" || transport == "httpupgrade" {
			b.WriteString("\n  ws-opts:")
			if path != "" {
				fmt.Fprintf(&b, "\n    path: %s", yamlQuote(path))
			}
			if host != "" {
				b.WriteString("\n    headers:")
				fmt.Fprintf(&b, "\n      Host: %s", yamlQuote(host))
			}
			if transport == "httpupgrade" {
				b.WriteString("\n    v2ray-http-upgrade: true")
			}
		}
	case "http":
		b.WriteString("\n  network: h2")
		path := node.Reality.TransportSettings["path"]
		host := node.Reality.TransportSettings["host"]
		if path != "" || host != "" {
			b.WriteString("\n  h2-opts:")
			if host != "" {
				b.WriteString("\n    host:")
				for _, item := range strings.Split(host, ",") {
					if trimmed := strings.TrimSpace(item); trimmed != "" {
						fmt.Fprintf(&b, "\n      - %s", yamlQuote(trimmed))
					}
				}
			}
			if path != "" {
				fmt.Fprintf(&b, "\n    path: %s", yamlQuote(path))
			}
		}
	}
	return b.String()
}

func clashShadowsocksEntry(node model.Node, endpoint PublishedEndpoint, name string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- name: %s\n", yamlQuote(name))
	b.WriteString("  type: ss\n")
	fmt.Fprintf(&b, "  server: %s\n", yamlQuote(endpoint.Address))
	fmt.Fprintf(&b, "  port: %d\n", endpoint.Port)
	fmt.Fprintf(&b, "  cipher: %s\n", yamlQuote(node.SS.Method))
	fmt.Fprintf(&b, "  password: %s\n", yamlQuote(node.SS.Password))
	b.WriteString("  udp: true")
	if stls := node.ShadowTLS; stls != nil {
		b.WriteString("\n  plugin: \"shadow-tls\"")
		b.WriteString("\n  plugin-opts:")
		fmt.Fprintf(&b, "\n    host: %s", yamlQuote(stls.HandshakeServer))
		fmt.Fprintf(&b, "\n    password: %s", yamlQuote(stls.Password))
		b.WriteString("\n    version: 3")
	}
	return b.String()
}

func singBoxRealityOutbounds(node model.Node, endpoint PublishedEndpoint, tag string) []map[string]any {
	outbound := map[string]any{
		"type":        "vless",
		"tag":         tag,
		"server":      endpoint.Address,
		"server_port": endpoint.Port,
		"uuid":        node.Reality.UUID,
		"tls": map[string]any{
			"enabled":     true,
			"server_name": node.Reality.ServerName,
			"utls": map[string]any{
				"enabled":     true,
				"fingerprint": node.Reality.Fingerprint,
			},
			"reality": map[string]any{
				"enabled":    true,
				"public_key": node.Reality.PublicKey,
				"short_id":   node.Reality.ShortIDs[0],
			},
		},
	}
	if node.Reality.Flow != "" {
		outbound["flow"] = node.Reality.Flow
	}
	if transport := singBoxClientTransport(*node.Reality); transport != nil {
		outbound["transport"] = transport
	}
	return []map[string]any{outbound}
}

func singBoxClientTransport(spec model.RealitySpec) map[string]any {
	transportType := spec.Transport
	if transportType == "" || transportType == "tcp" {
		return nil
	}
	transport := map[string]any{"type": transportType}
	for key, value := range spec.TransportSettings {
		if value == "" {
			continue
		}
		switch key {
		case "path", "service_name":
			transport[key] = value
		case "host":
			switch transportType {
			case "http":
				if strings.Contains(value, ",") {
					transport["host"] = strings.Split(value, ",")
				} else {
					transport["host"] = []string{value}
				}
			case "ws":
				transport["headers"] = map[string]string{"Host": value}
			case "httpupgrade":
				transport["host"] = value
			}
		}
	}
	return transport
}

func singBoxShadowsocksOutbounds(node model.Node, endpoint PublishedEndpoint, tag, detourTag string) []map[string]any {
	if stls := node.ShadowTLS; stls != nil {
		if detourTag == "" {
			detourTag = tag + "-shadowtls"
		}
		ssOutbound := map[string]any{
			"type":     "shadowsocks",
			"tag":      tag,
			"method":   node.SS.Method,
			"password": node.SS.Password,
			"detour":   detourTag,
		}
		stlsOutbound := map[string]any{
			"type":        "shadowtls",
			"tag":         detourTag,
			"server":      endpoint.Address,
			"server_port": endpoint.Port,
			"version":     3,
			"password":    stls.Password,
			"tls": map[string]any{
				"enabled":     true,
				"server_name": stls.HandshakeServer,
			},
		}
		return []map[string]any{ssOutbound, stlsOutbound}
	}
	return []map[string]any{{
		"type":        "shadowsocks",
		"tag":         tag,
		"server":      endpoint.Address,
		"server_port": endpoint.Port,
		"method":      node.SS.Method,
		"password":    node.SS.Password,
	}}
}

func singBoxClientJSON(outbounds []map[string]any) (string, error) {
	data, err := json.MarshalIndent(map[string]any{"outbounds": outbounds}, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// yamlQuote emits a YAML 1.2 double-quoted scalar with control characters,
// quotes, and backslashes escaped so untrusted node names cannot inject keys.
func yamlQuote(value string) string {
	var b strings.Builder
	b.Grow(len(value) + 2)
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// surgeShadowsocksMethods are the Shadowsocks methods Surge implements.
var surgeShadowsocksMethods = []string{
	"2022-blake3-aes-128-gcm", "2022-blake3-aes-256-gcm",
	"aes-128-gcm", "aes-192-gcm", "aes-256-gcm", "chacha20-ietf-poly1305", "xchacha20-ietf-poly1305", "none",
}

// surgeShadowsocksLine is empty when Surge cannot express the node. The
// password is quoted because Base64 keys contain '=', '+' and '/'.
func surgeShadowsocksLine(node model.Node, endpoint PublishedEndpoint) string {
	if !slices.Contains(surgeShadowsocksMethods, node.SS.Method) || strings.Contains(node.SS.Password, `"`) {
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

func surgeShadowTLS(stls model.ShadowTLSSpec) string {
	return fmt.Sprintf(", shadow-tls-password=%s, shadow-tls-sni=%s, shadow-tls-version=3", stls.Password, stls.HandshakeServer)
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
