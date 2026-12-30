package model

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

type Protocol string

const (
	ProtocolReality     Protocol = "vless-reality"
	ProtocolShadowsocks Protocol = "shadowsocks"
	ProtocolSnell       Protocol = "snell"
)

var ShadowsocksMethods = []string{
	"2022-blake3-aes-128-gcm",
	"2022-blake3-aes-256-gcm",
	"2022-blake3-chacha20-poly1305",
	"aes-128-gcm",
	"aes-192-gcm",
	"aes-256-gcm",
	"chacha20-ietf-poly1305",
	"xchacha20-ietf-poly1305",
	"none",
}

var (
	hostPattern      = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	shortIDPattern   = regexp.MustCompile(`^(?:[0-9a-fA-F]{2}){0,8}$`)
	sharedIPv4       = netip.MustParsePrefix("100.64.0.0/10")
	unitNamePattern  = regexp.MustCompile(`^portolan-(?:sing-box|realm@[a-zA-Z0-9_-]{1,96})\.service$`)
	unitStatePattern = regexp.MustCompile(`^[a-z-]{1,32}$`)
	versionPattern   = regexp.MustCompile(`^[0-9A-Za-z.+-]{0,64}$`)
	epochPattern     = regexp.MustCompile(`^[0-9A-Za-z:._-]{0,80}$`)
	interfacePattern = regexp.MustCompile(`^[0-9A-Za-z_.:@-]{1,15}$`)
)

type Server struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Address     string `json:"address"`
	IPv4Address string `json:"ipv4_address,omitempty"`
	IPv6Address string `json:"ipv6_address,omitempty"`
	EgressIPv4  bool   `json:"egress_ipv4"`
	EgressIPv6  bool   `json:"egress_ipv6"`
	Region      string `json:"region,omitempty"`
	// NATPorts lists the provider's port forwarding when the server shares its
	// public IPv4 address. Empty means every port is reachable.
	NATPorts []PortMapping `json:"nat_ports,omitempty"`
	// TrafficResetDay is the day of the month a traffic cycle starts, matching
	// the day a provider resets its allowance. Months without that day start
	// the cycle on their last day. 1 counts calendar months; zero means 1.
	TrafficResetDay int            `json:"traffic_reset_day"`
	AgentStatus     string         `json:"agent_status"`
	LastSeenAt      time.Time      `json:"last_seen_at,omitempty"`
	Runtime         *RuntimeStatus `json:"runtime,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
}

// RuntimeStatus is what an Agent observes on its own host: the desired-state
// revision of the active release, its own and the installed core versions,
// and the systemd state of every service that release defines.
type RuntimeStatus struct {
	AppliedRevision int64        `json:"applied_revision"`
	AgentVersion    string       `json:"agent_version"`
	SingBoxVersion  string       `json:"sing_box_version"`
	RealmVersion    string       `json:"realm_version"`
	Units           []UnitStatus `json:"units"`
	ReportedAt      time.Time    `json:"reported_at,omitzero"`
}

type UnitStatus struct {
	Name        string `json:"name"`
	ActiveState string `json:"active_state"`
	SubState    string `json:"sub_state"`
}

// Core is a proxy runtime the Agent runs. Its version is chosen in the panel.
type Core string

const (
	CoreSingBox Core = "sing-box"
	CoreRealm   Core = "realm"
)

func (c Core) Valid() bool { return c == CoreSingBox || c == CoreRealm }

// JobType names the Agent job that installs this core.
func (c Core) JobType() string { return "update-" + string(c) }

// CoreTarget is the release new installs receive and updates converge to,
// with the SHA-256 of each Linux archive by GOARCH.
type CoreTarget struct {
	Core      Core              `json:"core"`
	Version   string            `json:"version"`
	SHA256    map[string]string `json:"sha256"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// TrafficReport carries the cumulative byte counters an Agent reads on its
// host. Interface counters cover the network interfaces that hold a default
// route and restart from zero when the host boots (BootID changes). Port
// counters cover the TCP and UDP traffic of each listening port Portolan knows
// on the host and restart from zero when PortEpoch changes.
type TrafficReport struct {
	BootID     string             `json:"boot_id"`
	Interfaces []InterfaceTraffic `json:"interfaces"`
	PortEpoch  string             `json:"port_epoch,omitempty"`
	Ports      []PortTraffic      `json:"ports"`
	// PortError explains missing port counters: "nft_missing" when the host
	// has no nft command, "nft_failed" when nftables rejected the accounting
	// rules or could not be read.
	PortError string `json:"port_error,omitempty"`
}

// InterfaceTraffic is what a network interface received (RX) and sent (TX).
type InterfaceTraffic struct {
	Name string `json:"name"`
	RX   uint64 `json:"rx_bytes"`
	TX   uint64 `json:"tx_bytes"`
}

// PortTraffic is what a listening port received from its clients (RX) and
// sent back to them (TX), over TCP and UDP together.
type PortTraffic struct {
	Port uint16 `json:"port"`
	RX   uint64 `json:"rx_bytes"`
	TX   uint64 `json:"tx_bytes"`
}

const (
	TrafficPortsUnavailable = "nft_missing"
	TrafficPortsFailed      = "nft_failed"
)

func (r TrafficReport) Validate() error {
	if !epochPattern.MatchString(r.BootID) || !epochPattern.MatchString(r.PortEpoch) {
		return errors.New("traffic counter epoch is invalid")
	}
	if r.Interfaces == nil || len(r.Interfaces) > 32 || r.Ports == nil || len(r.Ports) > 1024 {
		return errors.New("traffic counters must be lists of at most 32 interfaces and 1024 ports")
	}
	if r.PortError != "" && r.PortError != TrafficPortsUnavailable && r.PortError != TrafficPortsFailed {
		return errors.New("traffic port error is invalid")
	}
	names := map[string]bool{}
	for _, item := range r.Interfaces {
		if !interfacePattern.MatchString(item.Name) || names[item.Name] || item.RX > math.MaxInt64 || item.TX > math.MaxInt64 {
			return fmt.Errorf("traffic counter for interface %q is invalid", item.Name)
		}
		names[item.Name] = true
	}
	ports := map[uint16]bool{}
	for _, item := range r.Ports {
		if item.Port == 0 || ports[item.Port] || item.RX > math.MaxInt64 || item.TX > math.MaxInt64 {
			return fmt.Errorf("traffic counter for port %d is invalid", item.Port)
		}
		ports[item.Port] = true
	}
	if len(r.Ports) > 0 && r.PortEpoch == "" {
		return errors.New("port counters require an epoch")
	}
	return nil
}

func (r RuntimeStatus) Validate() error {
	if r.AppliedRevision < 0 {
		return errors.New("applied revision is invalid")
	}
	if !versionPattern.MatchString(r.AgentVersion) || !versionPattern.MatchString(r.SingBoxVersion) || !versionPattern.MatchString(r.RealmVersion) {
		return errors.New("runtime version is invalid")
	}
	if r.Units == nil || len(r.Units) > 256 {
		return errors.New("runtime units must be a list of at most 256 entries")
	}
	for _, unit := range r.Units {
		if !unitNamePattern.MatchString(unit.Name) || !unitStatePattern.MatchString(unit.ActiveState) || !unitStatePattern.MatchString(unit.SubState) {
			return fmt.Errorf("runtime unit %q is invalid", unit.Name)
		}
	}
	return nil
}

func (s Server) Validate() error {
	name := strings.TrimSpace(s.Name)
	address := strings.TrimSpace(s.Address)
	if name == "" || len(name) > 96 {
		return errors.New("server name must contain 1 to 96 characters")
	}
	if address != "" && (len(address) > 253 || (net.ParseIP(address) == nil && !hostPattern.MatchString(address))) {
		return errors.New("server address must be an IP address or hostname")
	}
	if s.IPv4Address != "" && (!IsPublicRoutableIP(s.IPv4Address) || net.ParseIP(s.IPv4Address).To4() == nil) {
		return errors.New("server IPv4 address must be a publicly routable IPv4 address")
	}
	if s.IPv6Address != "" && (!IsPublicRoutableIP(s.IPv6Address) || net.ParseIP(s.IPv6Address).To4() != nil) {
		return errors.New("server IPv6 address must be a publicly routable IPv6 address")
	}
	if len(s.Region) > 32 {
		return errors.New("server region must not exceed 32 characters")
	}
	if s.TrafficResetDay < 0 || s.TrafficResetDay > 31 {
		return errors.New("traffic reset day must be between 1 and 31")
	}
	return validatePortMappings(s.NATPorts)
}

// IsPublicRoutableIP reports whether an address is suitable as an automatically
// discovered public ingress endpoint. In particular, 100.64.0.0/10 is shared
// carrier-grade NAT space (and is also used by Tailscale), not a public IPv4
// endpoint even though the standard library classifies it as global unicast.
func IsPublicRoutableIP(value string) bool {
	address, err := netip.ParseAddr(NormalizeHost(value))
	if err != nil {
		return false
	}
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() {
		return false
	}
	return !sharedIPv4.Contains(address)
}

// SelectServerTargetAddress chooses a target public ingress endpoint using the
// entry server's outbound stack. Public ingress addresses and outbound
// capabilities are deliberately separate: a server behind CGNAT can have no
// public IPv4 ingress while still reaching IPv4 targets. A hostname remains an
// explicit operator override.
func SelectServerTargetAddress(ingress, target Server) string {
	configured := NormalizeHost(target.Address)
	if configured != "" && net.ParseIP(configured) == nil {
		return configured
	}

	targetIPv4 := publicAddressForFamily(target.IPv4Address, true)
	targetIPv6 := publicAddressForFamily(target.IPv6Address, false)
	configuredIPv4 := ""
	configuredIPv6 := ""
	if IsPublicRoutableIP(configured) {
		if net.ParseIP(configured).To4() != nil {
			configuredIPv4 = configured
			if targetIPv4 == "" {
				targetIPv4 = configured
			}
		} else {
			configuredIPv6 = configured
			if targetIPv6 == "" {
				targetIPv6 = configured
			}
		}
	}

	egressIPv4 := ingress.EgressIPv4
	egressIPv6 := ingress.EgressIPv6
	egressFamilyKnown := egressIPv4 || egressIPv6
	if !egressFamilyKnown {
		// Backward compatibility for Agents that predate explicit egress
		// reporting. A public ingress address necessarily implies that the
		// corresponding local stack exists, but the inverse is not true.
		egressIPv4 = publicAddressForFamily(ingress.IPv4Address, true) != ""
		egressIPv6 = publicAddressForFamily(ingress.IPv6Address, false) != ""
		egressFamilyKnown = egressIPv4 || egressIPv6
	}
	if configuredIPv4 != "" && (!egressFamilyKnown || egressIPv4) {
		return configuredIPv4
	}
	if configuredIPv6 != "" && (!egressFamilyKnown || egressIPv6) {
		return configuredIPv6
	}
	if targetIPv4 != "" && (!egressFamilyKnown || egressIPv4) {
		return targetIPv4
	}
	if targetIPv6 != "" && (!egressFamilyKnown || egressIPv6) {
		return targetIPv6
	}
	if targetIPv4 != "" {
		return targetIPv4
	}
	if targetIPv6 != "" {
		return targetIPv6
	}
	return configured
}

func publicAddressForFamily(value string, ipv4 bool) string {
	value = NormalizeHost(value)
	ip := net.ParseIP(value)
	if !IsPublicRoutableIP(value) || ip == nil || (ip.To4() != nil) != ipv4 {
		return ""
	}
	return ip.String()
}

// ForwardProbe is measured by the ingress Agent. It describes reachability
// from the machine that actually carries traffic, rather than from the panel.
type ForwardProbe struct {
	ForwardID string    `json:"forward_id"`
	ServerID  string    `json:"server_id,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
	Attempts  int       `json:"attempts"`
	Successes int       `json:"successes"`
	LatencyMS float64   `json:"latency_ms"`
	JitterMS  float64   `json:"jitter_ms"`
	LossPct   float64   `json:"loss_percent"`
	Status    string    `json:"status"`
	LastError string    `json:"last_error,omitempty"`
}

func (p ForwardProbe) Validate() error {
	if strings.TrimSpace(p.ForwardID) == "" || p.Attempts < 1 || p.Attempts > 10 || p.Successes < 0 || p.Successes > p.Attempts {
		return errors.New("forward probe counts are invalid")
	}
	if p.LatencyMS < 0 || p.LatencyMS > 120000 || p.JitterMS < 0 || p.JitterMS > 120000 || p.LossPct < 0 || p.LossPct > 100 {
		return errors.New("forward probe metrics are invalid")
	}
	if !slices.Contains([]string{"stable", "degraded", "down", "unsupported"}, p.Status) {
		return errors.New("forward probe status is invalid")
	}
	if len(p.LastError) > 512 {
		return errors.New("forward probe error is too long")
	}
	return nil
}

type Node struct {
	ID         string       `json:"id"`
	ServerID   string       `json:"server_id"`
	Name       string       `json:"name"`
	Protocol   Protocol     `json:"protocol"`
	ListenPort uint16       `json:"listen_port"`
	Enabled    bool         `json:"enabled"`
	Managed    bool         `json:"managed"`
	Source     string       `json:"source,omitempty"`
	LastSeenAt time.Time    `json:"last_seen_at,omitempty"`
	Reality    *RealitySpec `json:"reality,omitempty"`
	SS         *SSSpec      `json:"shadowsocks,omitempty"`
	Snell      *SnellSpec   `json:"snell,omitempty"`
	// ShadowTLS wraps a Shadowsocks or Snell node: the TCP port completes a
	// real TLS handshake with HandshakeServer and passes authenticated
	// connections to the protocol behind it.
	ShadowTLS *ShadowTLSSpec `json:"shadow_tls,omitempty"`
	CreatedAt time.Time      `json:"created_at"`
}

type RealitySpec struct {
	UUID              string            `json:"uuid"`
	Flow              string            `json:"flow,omitempty"`
	HandshakeServer   string            `json:"handshake_server"`
	HandshakePort     uint16            `json:"handshake_port"`
	ServerName        string            `json:"server_name"`
	PrivateKey        string            `json:"private_key"`
	PublicKey         string            `json:"public_key"`
	ShortIDs          []string          `json:"short_ids"`
	Fingerprint       string            `json:"fingerprint"`
	Transport         string            `json:"transport"`
	TransportSettings map[string]string `json:"transport_settings,omitempty"`
	MaxTimeDifference string            `json:"max_time_difference,omitempty"`
}

type SSSpec struct {
	Method        string `json:"method"`
	Password      string `json:"password"`
	AllowInsecure bool   `json:"allow_insecure,omitempty"`
}

type SnellSpec struct {
	Version       int    `json:"version"`
	PSK           string `json:"psk"`
	ObfsMode      string `json:"obfs_mode,omitempty"`
	Mode          string `json:"mode,omitempty"`
	AllowInsecure bool   `json:"allow_insecure,omitempty"`
}

// ShadowTLSSpec is ShadowTLS v3 in strict mode, so the handshake server must
// support TLS 1.3. The domain is also the SNI clients send.
type ShadowTLSSpec struct {
	Password        string `json:"password"`
	HandshakeServer string `json:"handshake_server"`
	HandshakePort   uint16 `json:"handshake_port"`
}

type ForwardEngine string

const (
	ForwardSingBox ForwardEngine = "sing-box"
	ForwardRealm   ForwardEngine = "realm"
)

// Forward listens on ListenPort of the ingress server and dials TargetHost and
// TargetPort. A server or node target also records TargetServerPort, the host
// port on the target server, which NAT port forwarding maps to TargetPort.
type Forward struct {
	ID               string        `json:"id"`
	IngressServerID  string        `json:"ingress_server_id"`
	Name             string        `json:"name"`
	ListenPort       uint16        `json:"listen_port"`
	Networks         []string      `json:"networks"`
	TargetHost       string        `json:"target_host"`
	TargetPort       uint16        `json:"target_port"`
	TargetServerID   string        `json:"target_server_id,omitempty"`
	TargetNodeID     string        `json:"target_node_id,omitempty"`
	TargetServerPort uint16        `json:"target_server_port,omitempty"`
	Engine           ForwardEngine `json:"engine"`
	Enabled          bool          `json:"enabled"`
	CreatedAt        time.Time     `json:"created_at"`
	UpdatedAt        time.Time     `json:"updated_at,omitzero"`
}

func (n Node) Validate() error {
	return n.validate(false)
}

// ValidateExternal validates a read-only externally discovered node without
// imposing Portolan's managed authoring restrictions (such as matching Reality
// SNI/handshake, non-Cloudflare targets, non-empty short IDs, or 12-byte Snell PSKs).
func (n Node) ValidateExternal() error {
	return n.validate(true)
}

func (n Node) validate(external bool) error {
	if name := strings.TrimSpace(n.Name); name == "" || len(name) > 96 {
		return errors.New("node name must contain 1 to 96 characters")
	}
	if ContainsControl(n.Name) {
		return errors.New("node name must not contain control characters")
	}
	if n.ListenPort == 0 {
		return errors.New("listen port must be between 1 and 65535")
	}
	if n.ShadowTLS != nil {
		if n.Protocol != ProtocolShadowsocks && n.Protocol != ProtocolSnell {
			return errors.New("ShadowTLS can wrap only Shadowsocks and Snell nodes")
		}
		if err := n.ShadowTLS.Validate(); err != nil {
			return err
		}
	}
	switch n.Protocol {
	case ProtocolReality:
		if n.Reality == nil || n.SS != nil || n.Snell != nil {
			return errors.New("reality node must contain only reality settings")
		}
		if external {
			return n.Reality.ValidateExternal()
		}
		return n.Reality.Validate()
	case ProtocolShadowsocks:
		if n.SS == nil || n.Reality != nil || n.Snell != nil {
			return errors.New("shadowsocks node must contain only shadowsocks settings")
		}
		return n.SS.Validate()
	case ProtocolSnell:
		if n.Snell == nil || n.Reality != nil || n.SS != nil {
			return errors.New("snell node must contain only snell settings")
		}
		if external {
			return n.Snell.ValidateExternal()
		}
		return n.Snell.Validate()
	default:
		return fmt.Errorf("unsupported protocol %q", n.Protocol)
	}
}

func (r RealitySpec) Validate() error {
	return r.validate(false)
}

func (r RealitySpec) ValidateExternal() error {
	return r.validate(true)
}

func (r RealitySpec) validate(external bool) error {
	if strings.TrimSpace(r.UUID) == "" || strings.TrimSpace(r.PrivateKey) == "" || strings.TrimSpace(r.PublicKey) == "" {
		return errors.New("reality UUID and key pair are required")
	}
	if ContainsControl(r.UUID) || ContainsControl(r.PrivateKey) || ContainsControl(r.PublicKey) ||
		ContainsControl(r.HandshakeServer) || ContainsControl(r.ServerName) ||
		ContainsControl(r.Fingerprint) || ContainsControl(r.MaxTimeDifference) {
		return errors.New("reality settings must not contain control characters")
	}
	if r.Flow != "" && r.Flow != "xtls-rprx-vision" {
		return fmt.Errorf("unsupported reality flow %q", r.Flow)
	}
	if external {
		if !ValidHost(r.HandshakeServer) || !ValidHost(r.ServerName) {
			return errors.New("reality handshake server and server name must be valid hosts")
		}
	} else {
		if !validDomain(r.HandshakeServer) || !validDomain(r.ServerName) {
			return errors.New("reality handshake server and server name must be valid domain names, not IP addresses")
		}
		if !strings.EqualFold(strings.TrimSuffix(r.HandshakeServer, "."), strings.TrimSuffix(r.ServerName, ".")) {
			return errors.New("reality handshake server and client SNI must match")
		}
		serverName := strings.ToLower(strings.TrimSuffix(r.ServerName, "."))
		if serverName == "cloudflare.com" || strings.HasSuffix(serverName, ".cloudflare.com") {
			return errors.New("Cloudflare is not accepted as a default Reality target; choose a TLS 1.3 and H2 site validated from the deployment server")
		}
	}
	if r.HandshakePort == 0 {
		return errors.New("reality handshake port is required")
	}
	if !external && len(r.ShortIDs) == 0 {
		return errors.New("at least one reality short ID is required")
	}
	for _, id := range r.ShortIDs {
		if !shortIDPattern.MatchString(id) {
			return fmt.Errorf("invalid reality short ID %q", id)
		}
	}
	if r.Fingerprint == "" {
		return errors.New("reality client fingerprint is required")
	}
	transport := valueOr(r.Transport, "tcp")
	if !slices.Contains([]string{"tcp", "http", "ws", "grpc", "httpupgrade"}, transport) {
		return fmt.Errorf("unsupported reality transport %q", r.Transport)
	}
	for key, value := range r.TransportSettings {
		if !AllowedRealityTransportSetting(transport, key) {
			return fmt.Errorf("unsupported reality transport setting %q for transport %q", key, transport)
		}
		if ContainsControl(value) {
			return fmt.Errorf("reality transport setting %q must not contain control characters", key)
		}
	}
	return nil
}

// AllowedRealityTransportSetting reports whether key is a permitted
// TransportSettings entry for the given Reality transport.
func AllowedRealityTransportSetting(transport, key string) bool {
	switch valueOr(transport, "tcp") {
	case "http", "ws", "httpupgrade":
		return key == "path" || key == "host"
	case "grpc":
		return key == "service_name"
	default:
		return false
	}
}

func (s SSSpec) Validate() error {
	if !slices.Contains(ShadowsocksMethods, s.Method) {
		return fmt.Errorf("unsupported shadowsocks method %q", s.Method)
	}
	if s.Method == "none" && !s.AllowInsecure {
		return errors.New("shadowsocks method none requires allow_insecure")
	}
	if strings.TrimSpace(s.Password) == "" {
		return errors.New("shadowsocks password is required")
	}
	if ContainsControl(s.Password) {
		return errors.New("shadowsocks password must not contain control characters")
	}
	return nil
}

func (s SnellSpec) Validate() error {
	return s.validate(false)
}

func (s SnellSpec) ValidateExternal() error {
	return s.validate(true)
}

func (s SnellSpec) validate(external bool) error {
	if external {
		if s.Version != 4 && s.Version != 5 && s.Version != 6 {
			return errors.New("snell version must be 4, 5 or 6")
		}
		if strings.TrimSpace(s.PSK) == "" || len(s.PSK) > 255 {
			return errors.New("snell PSK must be 1 to 255 bytes")
		}
	} else {
		if s.Version != 5 && s.Version != 6 {
			return errors.New("snell version must be 5 or 6")
		}
		if len(s.PSK) < 12 || len(s.PSK) > 255 {
			return errors.New("snell PSK must be 12 to 255 bytes")
		}
	}
	if ContainsControl(s.PSK) {
		return errors.New("snell PSK must not contain control characters")
	}
	if (s.Version == 4 || s.Version == 5) && !slices.Contains([]string{"", "none", "http"}, s.ObfsMode) {
		return fmt.Errorf("unsupported snell v%d obfs mode %q", s.Version, s.ObfsMode)
	}
	if s.Version == 6 {
		if !slices.Contains([]string{"", "default", "unshaped", "unsafe-raw"}, s.Mode) {
			return fmt.Errorf("unsupported snell v6 mode %q", s.Mode)
		}
		if s.Mode == "unsafe-raw" && !s.AllowInsecure {
			return errors.New("snell unsafe-raw mode requires allow_insecure")
		}
	}
	return nil
}

func (s ShadowTLSSpec) Validate() error {
	if strings.TrimSpace(s.Password) == "" {
		return errors.New("ShadowTLS password is required")
	}
	if ContainsControl(s.Password) {
		return errors.New("ShadowTLS password must not contain control characters")
	}
	if ContainsControl(s.HandshakeServer) || !validDomain(s.HandshakeServer) {
		return errors.New("ShadowTLS handshake server must be a valid domain name, not an IP address")
	}
	if s.HandshakePort == 0 {
		return errors.New("ShadowTLS handshake port is required")
	}
	return nil
}

// ContainsControl reports whether value contains any control character or
// Unicode line separator.
func ContainsControl(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

// ValidHost reports whether value normalizes to a valid IP literal or hostname.
func ValidHost(value string) bool {
	host := NormalizeHost(value)
	return host != "" && len(host) <= 253 && (net.ParseIP(host) != nil || hostPattern.MatchString(host))
}

func (f Forward) Validate() error {
	if name := strings.TrimSpace(f.Name); name == "" || len(name) > 96 || f.ListenPort == 0 || f.TargetPort == 0 {
		return errors.New("forward name, listen port and target port are required")
	}
	target := NormalizeHost(f.TargetHost)
	if len(target) > 253 || (net.ParseIP(target) == nil && !hostPattern.MatchString(target)) {
		return errors.New("forward target host is invalid")
	}
	if f.TargetServerID != "" && f.TargetServerID == f.IngressServerID && f.ServicePort() == f.ListenPort {
		return errors.New("forward cannot target its own listening port")
	}
	if f.Engine != ForwardSingBox && f.Engine != ForwardRealm {
		return fmt.Errorf("unsupported forward engine %q", f.Engine)
	}
	if len(f.Networks) == 0 {
		return errors.New("at least one forward network is required")
	}
	for _, network := range f.Networks {
		if network != "tcp" && network != "udp" {
			return fmt.Errorf("unsupported forward network %q", network)
		}
	}
	return nil
}

// ServicePort is the host port on the target server. Forwards saved before
// TargetServerPort existed dial the host port directly.
func (f Forward) ServicePort() uint16 {
	if f.TargetServerPort != 0 {
		return f.TargetServerPort
	}
	return f.TargetPort
}

// NormalizeHost keeps hostnames unchanged and stores IP literals without URL
// brackets. Callers that need host:port syntax should add brackets with
// net.JoinHostPort so IPv4 and IPv6 share one canonical representation.
func NormalizeHost(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		value = value[1 : len(value)-1]
	}
	if ip := net.ParseIP(value); ip != nil {
		return ip.String()
	}
	return value
}

func validDomain(value string) bool {
	value = strings.TrimSuffix(strings.TrimSpace(value), ".")
	return value != "" && net.ParseIP(value) == nil && hostPattern.MatchString(value) && strings.Contains(value, ".")
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
