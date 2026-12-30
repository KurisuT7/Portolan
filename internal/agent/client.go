package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	applyconfig "github.com/KurisuT7/Portolan/internal/apply"
	"github.com/KurisuT7/Portolan/internal/buildinfo"
	"github.com/KurisuT7/Portolan/internal/discovery"
	"github.com/KurisuT7/Portolan/internal/model"
	"github.com/KurisuT7/Portolan/internal/traffic"
)

type Config struct {
	PanelURL           string        `json:"panel_url"`
	ServerID           string        `json:"server_id"`
	AgentToken         string        `json:"agent_token"`
	RuntimeRoot        string        `json:"runtime_root"`
	SingBoxBinary      string        `json:"sing_box_binary"`
	RealmBinary        string        `json:"realm_binary"`
	SystemctlBinary    string        `json:"systemctl_binary"`
	PollInterval       time.Duration `json:"poll_interval"`
	AllowInsecureHTTP  bool          `json:"allow_insecure_http"`
	SkipServiceActions bool          `json:"skip_service_actions,omitempty"`
	// Path is the file the configuration was loaded from.
	Path string `json:"-"`
}

type Client struct {
	config             Config
	http               *http.Client
	forwardsMu         sync.Mutex
	forwards           []model.Forward
	forwardsFreshUntil time.Time
	// hostMu guards local host release mutations (Lock) and local reads of the
	// active release (RLock). It is never held across network I/O.
	hostMu sync.RWMutex
	// statusReqMu guards hostChanging, hostGen, and active status HTTP
	// cancellations so a runtime report read before a host-changing job is
	// cancelled and dropped instead of overtaking that job's completion report.
	// Downloads run outside hostMu and beginHostChange so heartbeats stay live.
	statusReqMu   sync.Mutex
	hostChanging  int
	hostGen       uint64
	statusReqSeq  uint64
	statusCancels map[uint64]context.CancelFunc
	rpcTimeout    time.Duration
	traffic       *traffic.Collector
	// discoveredPorts are the ports of the existing nodes found by the last
	// discovery scan; their traffic is counted like that of managed ports.
	discoveredMu    sync.Mutex
	discoveredPorts []uint16
	// executable is this Agent's binary, which an update replaces.
	executable      string
	run             func(context.Context, string, ...string) (string, error)
	updateRetryBase time.Duration
	// replacing is set while this process replaces its own binary, so that the
	// update record it writes is left to the next process.
	replacing atomic.Bool
	metadata  *metadataDetector
	downloads downloadPolicy
}

type downloadPolicy struct {
	timeout        time.Duration
	headerTimeout  time.Duration
	idleTimeout    time.Duration
	speedGrace     time.Duration
	minBytesPerSec int64
	checkInterval  time.Duration
}

type Enrollment struct {
	ServerID   string `json:"server_id"`
	AgentToken string `json:"agent_token"`
}

var errStatusSuperseded = errors.New("runtime status report superseded by host change")

const (
	publicAddressesHeader  = "X-Portolan-Public-Addresses"
	egressFamiliesHeader   = "X-Portolan-Egress-Families"
	agentJobLongPoll       = 60 * time.Second
	forwardListFreshness   = time.Minute
	discoveryInterval      = 10 * time.Minute
	discoveryRetry         = time.Minute
	statusInterval         = 30 * time.Second
	trafficInterval        = 30 * time.Second
	jobCompleteTimeout     = 15 * time.Second
	coreDownloadTimeout    = 15 * time.Minute
	downloadHeaderTimeout  = 45 * time.Second
	downloadIdleTimeout    = 45 * time.Second
	downloadSpeedGrace     = 60 * time.Second
	downloadMinBytesPerSec = 16 << 10
	downloadCheckInterval  = 5 * time.Second
	maxCoreArchiveBytes    = 512 << 20
)

type networkReport struct {
	PublicAddresses []string
	EgressFamilies  []string
}

func New(config Config) (*Client, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	executable, _ := os.Executable()
	return &Client{
		config:     config,
		http:       &http.Client{Timeout: 75 * time.Second, Transport: cloneDefaultTransport()},
		traffic:    &traffic.Collector{ProcRoot: "/proc", Accounting: &traffic.Accounting{}},
		executable: executable,
		run:        runCommand,
		metadata:   &metadataDetector{},
	}, nil
}

func cloneDefaultTransport() *http.Transport {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok && transport != nil {
		return transport.Clone()
	}
	return &http.Transport{}
}

func Enroll(ctx context.Context, panelURL, enrollmentToken string, allowInsecureHTTP bool) (Enrollment, error) {
	if err := validatePanelURL(panelURL, allowInsecureHTTP); err != nil {
		return Enrollment{}, err
	}
	network := collectNetworkReport(ctx, &metadataDetector{})
	body, _ := json.Marshal(struct {
		EnrollmentToken string   `json:"enrollment_token"`
		PublicAddresses []string `json:"public_addresses"`
		EgressFamilies  []string `json:"egress_families"`
	}{
		EnrollmentToken: enrollmentToken,
		PublicAddresses: network.PublicAddresses,
		EgressFamilies:  network.EgressFamilies,
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(panelURL, "/")+"/api/v1/agent/enroll", bytes.NewReader(body))
	if err != nil {
		return Enrollment{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "portolan-agent/"+buildinfo.Version)
	response, err := (&http.Client{Timeout: 20 * time.Second}).Do(request)
	if err != nil {
		return Enrollment{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		return Enrollment{}, responseError(response)
	}
	var enrollment Enrollment
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&enrollment); err != nil {
		return Enrollment{}, err
	}
	if enrollment.ServerID == "" || enrollment.AgentToken == "" {
		return Enrollment{}, errors.New("panel returned incomplete enrollment credentials")
	}
	return enrollment, nil
}

func collectNetworkReport(ctx context.Context, detector *metadataDetector) networkReport {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return networkReport{}
	}
	return networkReportWithMetadata(ctx, addresses, detector)
}

func networkReportWithMetadata(ctx context.Context, addresses []net.Addr, detector *metadataDetector) networkReport {
	report := networkReportFromAddresses(addresses)
	if detector == nil || !hasNetworkItem(report.EgressFamilies, "ipv4") || hasPublicIPv4(report.PublicAddresses) {
		return report
	}
	if publicIPv4 := detector.publicIPv4(ctx); publicIPv4 != "" {
		report.PublicAddresses = append([]string{publicIPv4}, report.PublicAddresses...)
	}
	return report
}

func hasNetworkItem(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func hasPublicIPv4(addresses []string) bool {
	for _, value := range addresses {
		if ip := net.ParseIP(value); ip != nil && ip.To4() != nil {
			return true
		}
	}
	return false
}

func networkReportFromAddresses(addresses []net.Addr) networkReport {
	unique := make(map[string]struct{})
	publicAddresses := make([]string, 0, len(addresses))
	egressIPv4 := false
	egressIPv6 := false
	for _, address := range addresses {
		host, _, splitErr := net.ParseCIDR(address.String())
		if splitErr != nil {
			host = net.ParseIP(address.String())
		}
		if host == nil || host.IsUnspecified() || host.IsLoopback() || host.IsLinkLocalUnicast() || host.IsMulticast() {
			continue
		}
		value := host.String()
		if host.To4() != nil {
			egressIPv4 = true
		} else {
			egressIPv6 = true
		}
		if !model.IsPublicRoutableIP(value) {
			continue
		}
		if _, exists := unique[value]; exists {
			continue
		}
		unique[value] = struct{}{}
		publicAddresses = append(publicAddresses, value)
	}
	sort.SliceStable(publicAddresses, func(left, right int) bool {
		return (net.ParseIP(publicAddresses[left]).To4() != nil) && net.ParseIP(publicAddresses[right]).To4() == nil
	})
	egressFamilies := make([]string, 0, 2)
	if egressIPv4 {
		egressFamilies = append(egressFamilies, "ipv4")
	}
	if egressIPv6 {
		egressFamilies = append(egressFamilies, "ipv6")
	}
	return networkReport{PublicAddresses: publicAddresses, EgressFamilies: egressFamilies}
}

func (c Config) Validate() error {
	if c.ServerID == "" || len(c.AgentToken) < 32 {
		return errors.New("server ID and agent token are required")
	}
	if err := validatePanelURL(c.PanelURL, c.AllowInsecureHTTP); err != nil {
		return err
	}
	if !filepath.IsAbs(c.RuntimeRoot) {
		return errors.New("runtime root must be an absolute path")
	}
	return nil
}

func SaveConfig(path string, config Config) error {
	if err := config.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(temporary, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var config Config
	if err := json.Unmarshal(data, &config); err != nil {
		return Config{}, err
	}
	if config.PollInterval <= 0 {
		config.PollInterval = 15 * time.Second
	}
	config.Path = path
	return config, config.Validate()
}

func (c *Client) Run(ctx context.Context, once bool) error {
	if err := applyconfig.RepairCoreModes(c.applyOptions()); err != nil {
		slog.Warn("making the cores executable for their services failed", "error", err)
	}
	if once {
		return c.runOnce(ctx)
	}
	if err := c.settleUpdate(ctx); err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan error, 5)
	go func() { results <- c.runJobLoop(runCtx) }()
	go func() { results <- c.runProbeLoop(runCtx) }()
	go func() { results <- c.runDiscoveryLoop(runCtx) }()
	go func() { results <- c.runStatusLoop(runCtx) }()
	go func() { results <- c.runTrafficLoop(runCtx) }()

	errorsSeen := []error{<-results}
	cancel()
	errorsSeen = append(errorsSeen, <-results, <-results, <-results, <-results)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, err := range errorsSeen {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return errorsSeen[0]
}

func (c *Client) runOnce(ctx context.Context) error {
	if !c.finishUpdate(ctx) {
		return errors.New("pending Agent update could not be confirmed")
	}
	if err := c.discoverAndReport(ctx); err != nil {
		slog.Warn("existing node discovery report failed", "error", err)
	}
	job, err := c.nextJob(ctx, 0)
	if err != nil {
		return err
	}
	if job != nil {
		result, jobErr := c.executeJob(ctx, *job)
		if errors.Is(jobErr, ErrReplaced) {
			return jobErr
		}
		if err := c.completeJob(ctx, job.ID, jobErr == nil, result); err != nil {
			return err
		}
		if jobErr != nil {
			return jobErr
		}
	}
	if err := c.reportStatus(ctx); err != nil {
		return err
	}
	return c.probeAndReport(ctx)
}

func (c *Client) runJobLoop(ctx context.Context) error {
	backoff := time.Second
	for {
		job, err := c.nextJob(ctx, agentJobLongPoll)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Warn("Agent job poll failed", "error", err)
			if !wait(ctx, backoff) {
				return ctx.Err()
			}
			backoff = minimumDuration(backoff*2, time.Minute)
			continue
		}
		backoff = time.Second
		if job != nil {
			jobErr := c.handleJob(ctx, *job)
			if errors.Is(jobErr, ErrReplaced) {
				return jobErr
			}
			if jobErr != nil {
				slog.Warn("Agent job failed", "job", job.ID, "type", job.Type, "error", jobErr)
			}
			if job.Type != "probe" {
				statusCtx := ctx
				var cancel context.CancelFunc
				if statusCtx.Err() != nil {
					statusCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), jobCompleteTimeout)
				}
				if err := c.reportStatus(statusCtx); err != nil && !errors.Is(err, errStatusSuperseded) && ctx.Err() == nil {
					slog.Warn("runtime status report failed", "error", err)
				}
				if cancel != nil {
					cancel()
				}
			}
		}
	}
}

func (c *Client) handleJob(ctx context.Context, job agentproto.Job) error {
	complete := func(result string, jobErr error) {
		if err := c.completeJob(ctx, job.ID, jobErr == nil, result); err != nil {
			slog.Warn("Agent job completion report failed", "job", job.ID, "error", err)
		}
	}
	switch job.Type {
	case "sync":
		c.beginHostChange()
		defer c.endHostChange()
		c.hostMu.Lock()
		result, jobErr := c.applyJob(ctx, job)
		c.hostMu.Unlock()
		complete(result, jobErr)
		return jobErr
	case model.CoreSingBox.JobType():
		return c.handleCoreUpdateJob(ctx, model.CoreSingBox, job, complete)
	case model.CoreRealm.JobType():
		return c.handleCoreUpdateJob(ctx, model.CoreRealm, job, complete)
	case agentproto.AgentUpdateJob:
		return c.handleAgentUpdateJob(ctx, job, complete)
	default:
		result, jobErr := c.executeJob(ctx, job)
		complete(result, jobErr)
		return jobErr
	}
}

func (c *Client) handleCoreUpdateJob(ctx context.Context, core model.Core, job agentproto.Job, complete func(string, error)) error {
	payload, archive, result, err := c.prepareCoreUpdate(ctx, core, job)
	if err != nil {
		complete(result, err)
		return err
	}
	defer os.Remove(archive)
	c.beginHostChange()
	defer c.endHostChange()
	c.hostMu.Lock()
	result, jobErr := c.applyCoreUpdate(ctx, core, payload, archive)
	c.hostMu.Unlock()
	complete(result, jobErr)
	return jobErr
}

func (c *Client) handleAgentUpdateJob(ctx context.Context, job agentproto.Job, complete func(string, error)) error {
	prepared, result, err := c.prepareAgentUpdate(ctx, job)
	if err != nil {
		complete(result, err)
		return err
	}
	if prepared.staged != "" {
		defer os.Remove(prepared.staged)
	}
	if prepared.alreadyCurrent {
		complete(result, nil)
		return nil
	}
	c.beginHostChange()
	defer c.endHostChange()
	c.hostMu.Lock()
	result, jobErr := c.applyAgentUpdate(ctx, job, prepared)
	c.hostMu.Unlock()
	if errors.Is(jobErr, ErrReplaced) {
		// The next Agent process completes the job.
		return jobErr
	}
	complete(result, jobErr)
	return jobErr
}

func (c *Client) runStatusLoop(ctx context.Context) error {
	for {
		if err := c.reportStatus(ctx); err != nil {
			if ctx.Err() == nil && !errors.Is(err, errStatusSuperseded) {
				slog.Warn("runtime status report failed", "error", err)
			}
		}
		if !wait(ctx, statusInterval) {
			return ctx.Err()
		}
	}
}

func (c *Client) effectiveRPCTimeout() time.Duration {
	if c.rpcTimeout > 0 {
		return c.rpcTimeout
	}
	return jobCompleteTimeout
}

func (c *Client) beginHostChange() {
	c.statusReqMu.Lock()
	c.hostChanging++
	c.hostGen++
	for id, cancel := range c.statusCancels {
		cancel()
		delete(c.statusCancels, id)
	}
	c.statusReqMu.Unlock()
}

func (c *Client) endHostChange() {
	c.statusReqMu.Lock()
	c.hostChanging--
	c.hostGen++
	c.statusReqMu.Unlock()
}

func (c *Client) snapshotStatusGen() (uint64, bool) {
	c.statusReqMu.Lock()
	defer c.statusReqMu.Unlock()
	if c.hostChanging > 0 {
		return 0, false
	}
	return c.hostGen, true
}

func (c *Client) startStatusRequest(ctx context.Context, gen uint64) (context.Context, func(), bool) {
	c.statusReqMu.Lock()
	if c.hostChanging > 0 || c.hostGen != gen {
		c.statusReqMu.Unlock()
		return nil, nil, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.effectiveRPCTimeout())
	c.statusReqSeq++
	id := c.statusReqSeq
	if c.statusCancels == nil {
		c.statusCancels = map[uint64]context.CancelFunc{}
	}
	c.statusCancels[id] = cancel
	c.statusReqMu.Unlock()
	cleanup := func() {
		c.statusReqMu.Lock()
		delete(c.statusCancels, id)
		c.statusReqMu.Unlock()
		cancel()
	}
	return reqCtx, cleanup, true
}

func (c *Client) statusSuperseded(gen uint64) bool {
	c.statusReqMu.Lock()
	defer c.statusReqMu.Unlock()
	return c.hostChanging > 0 || c.hostGen != gen
}

func (c *Client) reportStatus(ctx context.Context) error {
	if _, ok := c.snapshotStatusGen(); !ok {
		return errStatusSuperseded
	}
	c.hostMu.RLock()
	gen, ok := c.snapshotStatusGen()
	if !ok {
		c.hostMu.RUnlock()
		return errStatusSuperseded
	}
	status, err := applyconfig.Inspect(ctx, c.applyOptions())
	c.hostMu.RUnlock()
	if err != nil {
		return err
	}
	status.AgentVersion = buildinfo.Version
	body, err := json.Marshal(status)
	if err != nil {
		return err
	}
	reqCtx, cleanup, ok := c.startStatusRequest(ctx, gen)
	if !ok {
		return errStatusSuperseded
	}
	defer cleanup()
	request, err := c.request(reqCtx, http.MethodPost, "/api/v1/agent/status", bytes.NewReader(body))
	if err != nil {
		if ctx.Err() == nil && c.statusSuperseded(gen) {
			return errStatusSuperseded
		}
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() == nil && c.statusSuperseded(gen) {
			return errStatusSuperseded
		}
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return responseError(response)
	}
	return nil
}

func (c *Client) applyOptions() applyconfig.Options {
	return applyconfig.Options{
		RuntimeRoot: c.config.RuntimeRoot, SingBoxBinary: c.config.SingBoxBinary, RealmBinary: c.config.RealmBinary,
		SystemctlBinary: c.config.SystemctlBinary, SkipServiceActions: c.config.SkipServiceActions,
	}
}

func (c *Client) runTrafficLoop(ctx context.Context) error {
	for {
		if err := c.reportTraffic(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("traffic report failed", "error", err)
		}
		if !wait(ctx, trafficInterval) {
			return ctx.Err()
		}
	}
}

// reportTraffic sends the current counters of the host's public interfaces
// and of every port the active release or an existing node listens on.
func (c *Client) reportTraffic(ctx context.Context) error {
	c.hostMu.RLock()
	ports, err := applyconfig.ActivePorts(c.config.RuntimeRoot)
	c.hostMu.RUnlock()

	var report model.TrafficReport
	if err != nil {
		slog.Warn("failed to read active release ports for traffic accounting; skipping nftables update", "error", err)
		report = c.traffic.ReportWithPortError(model.TrafficPortsFailed)
	} else {
		c.discoveredMu.Lock()
		ports = append(ports, c.discoveredPorts...)
		c.discoveredMu.Unlock()
		report = c.traffic.Report(ctx, ports)
	}
	body, err := json.Marshal(report)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.effectiveRPCTimeout())
	defer cancel()
	request, err := c.request(reqCtx, http.MethodPost, "/api/v1/agent/traffic", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return responseError(response)
	}
	return nil
}

func (c *Client) runProbeLoop(ctx context.Context) error {
	for {
		if err := c.probeAndReport(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("periodic forward probe failed", "error", err)
		}
		if !wait(ctx, c.config.PollInterval) {
			return ctx.Err()
		}
	}
}

func (c *Client) runDiscoveryLoop(ctx context.Context) error {
	for {
		next := discoveryInterval
		if err := c.discoverAndReport(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Warn("existing node discovery report failed", "error", err)
			next = discoveryRetry
		}
		if !wait(ctx, next) {
			return ctx.Err()
		}
	}
}

func (c *Client) discoverAndReport(ctx context.Context) error {
	report := discovery.ScanSystem(ctx)
	if len(report.Warnings) > 0 {
		slog.Warn("existing node discovery completed with ignored configurations",
			"warnings", len(report.Warnings),
			"summary", summarizeDiscoveryWarnings(report.Warnings, 8),
		)
	}
	ports := make([]uint16, 0, len(report.Items))
	for _, item := range report.Items {
		ports = append(ports, item.ListenPort)
	}
	c.discoveredMu.Lock()
	c.discoveredPorts = ports
	c.discoveredMu.Unlock()
	body, err := json.Marshal(map[string]any{"items": report.Items})
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.effectiveRPCTimeout())
	defer cancel()
	request, err := c.request(reqCtx, http.MethodPost, "/api/v1/agent/discovered-nodes", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return responseError(response)
	}
	return nil
}

func summarizeDiscoveryWarnings(warnings []string, limit int) string {
	seen := make(map[string]struct{}, len(warnings))
	items := make([]string, 0, min(len(warnings), limit))
	extra := 0
	for _, warning := range warnings {
		warning = strings.TrimSpace(warning)
		if warning == "" {
			continue
		}
		if _, dup := seen[warning]; dup {
			continue
		}
		seen[warning] = struct{}{}
		if len(items) < limit {
			items = append(items, warning)
		} else {
			extra++
		}
	}
	if extra > 0 {
		items = append(items, fmt.Sprintf("+%d more", extra))
	}
	return strings.Join(items, "; ")
}

func (c *Client) probeAndReport(ctx context.Context) error {
	forwards, err := c.periodicForwards(ctx)
	if err != nil {
		return err
	}
	enabled := make([]model.Forward, 0, len(forwards))
	for _, forward := range forwards {
		if forward.Enabled {
			enabled = append(enabled, forward)
		}
	}
	forwards = enabled
	if len(forwards) == 0 {
		return nil
	}
	results := make([]model.ForwardProbe, len(forwards))
	var waitGroup sync.WaitGroup
	for index, forward := range forwards {
		waitGroup.Add(1)
		go func(index int, forward model.Forward) {
			defer waitGroup.Done()
			results[index] = probeForward(ctx, forward)
		}(index, forward)
	}
	waitGroup.Wait()
	return c.reportProbes(ctx, results)
}

func (c *Client) listForwards(ctx context.Context) ([]model.Forward, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.effectiveRPCTimeout())
	defer cancel()
	request, err := c.request(reqCtx, http.MethodGet, "/api/v1/agent/forwards", nil)
	if err != nil {
		return nil, err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, responseError(response)
	}
	var payload struct {
		Items []model.Forward `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	c.rememberForwards(payload.Items)
	return payload.Items, nil
}

func (c *Client) periodicForwards(ctx context.Context) ([]model.Forward, error) {
	c.forwardsMu.Lock()
	if time.Now().Before(c.forwardsFreshUntil) {
		forwards := append([]model.Forward(nil), c.forwards...)
		c.forwardsMu.Unlock()
		return forwards, nil
	}
	c.forwardsMu.Unlock()
	return c.listForwards(ctx)
}

func (c *Client) rememberForwards(forwards []model.Forward) {
	c.forwardsMu.Lock()
	defer c.forwardsMu.Unlock()
	c.forwards = append([]model.Forward(nil), forwards...)
	c.forwardsFreshUntil = time.Now().Add(forwardListFreshness)
}

func (c *Client) reportProbes(ctx context.Context, results []model.ForwardProbe) error {
	body, _ := json.Marshal(map[string]any{"items": results})
	reqCtx, cancel := context.WithTimeout(ctx, c.effectiveRPCTimeout())
	defer cancel()
	report, err := c.request(reqCtx, http.MethodPost, "/api/v1/agent/forward-probes", bytes.NewReader(body))
	if err != nil {
		return err
	}
	report.Header.Set("Content-Type", "application/json")
	reportResponse, err := c.http.Do(report)
	if err != nil {
		return err
	}
	defer reportResponse.Body.Close()
	if reportResponse.StatusCode != http.StatusNoContent {
		return responseError(reportResponse)
	}
	return nil
}

func (c *Client) runImmediateProbe(ctx context.Context, forwardID string) (model.ForwardProbe, error) {
	forwards, err := c.listForwards(ctx)
	if err != nil {
		return model.ForwardProbe{}, err
	}
	for _, forward := range forwards {
		if forward.ID != forwardID {
			continue
		}
		probe := probeForward(ctx, forward)
		if err := c.reportProbes(ctx, []model.ForwardProbe{probe}); err != nil {
			return model.ForwardProbe{}, err
		}
		return probe, nil
	}
	return model.ForwardProbe{}, errors.New("requested forward is no longer assigned to this Agent")
}

func probeForward(ctx context.Context, forward model.Forward) model.ForwardProbe {
	probe := model.ForwardProbe{ForwardID: forward.ID, CheckedAt: time.Now().UTC(), Attempts: 3}
	if !containsNetwork(forward.Networks, "tcp") {
		probe.Status = "unsupported"
		probe.LastError = "generic UDP reachability requires an application-aware responder"
		return probe
	}
	address := net.JoinHostPort(model.NormalizeHost(forward.TargetHost), fmt.Sprint(forward.TargetPort))
	latencies := make([]float64, 0, probe.Attempts)
	for attempt := 0; attempt < probe.Attempts; attempt++ {
		started := time.Now()
		attemptCtx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
		connection, err := (&net.Dialer{}).DialContext(attemptCtx, "tcp", address)
		cancel()
		if err != nil {
			probe.LastError = err.Error()
			continue
		}
		_ = connection.Close()
		probe.Successes++
		latencies = append(latencies, float64(time.Since(started).Microseconds())/1000)
	}
	probe.LossPct = 100 * float64(probe.Attempts-probe.Successes) / float64(probe.Attempts)
	if len(latencies) > 0 {
		sort.Float64s(latencies)
		probe.LatencyMS = roundMetric(latencies[len(latencies)/2])
		if len(latencies) > 1 {
			var total float64
			for index := 1; index < len(latencies); index++ {
				total += math.Abs(latencies[index] - latencies[index-1])
			}
			probe.JitterMS = roundMetric(total / float64(len(latencies)-1))
		}
	}
	switch {
	case probe.Successes == 0:
		probe.Status = "down"
	case probe.LossPct > 0 || probe.JitterMS > 30 || probe.LatencyMS > 500:
		probe.Status = "degraded"
	default:
		probe.Status = "stable"
	}
	return probe
}

func containsNetwork(networks []string, expected string) bool {
	for _, network := range networks {
		if network == expected {
			return true
		}
	}
	return false
}

func roundMetric(value float64) float64 { return math.Round(value*10) / 10 }

func (c *Client) nextJob(ctx context.Context, longPoll time.Duration) (*agentproto.Job, error) {
	waitSeconds := int(math.Ceil(longPoll.Seconds()))
	path := fmt.Sprintf("/api/v1/agent/jobs/next?wait=%d", waitSeconds)
	reqCtx := ctx
	if longPoll <= 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, c.effectiveRPCTimeout())
		defer cancel()
	}
	request, err := c.request(reqCtx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, responseError(response)
	}
	var job agentproto.Job
	if err := json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(&job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (c *Client) executeJob(ctx context.Context, job agentproto.Job) (string, error) {
	switch job.Type {
	case "sync":
		return c.applyJob(ctx, job)
	case "probe":
		var payload agentproto.ProbeJobPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil || payload.ForwardID == "" {
			return "invalid immediate probe request", errors.New("invalid immediate probe request")
		}
		probe, err := c.runImmediateProbe(ctx, payload.ForwardID)
		if err != nil {
			return err.Error(), err
		}
		result, _ := json.Marshal(probe)
		return string(result), nil
	case model.CoreSingBox.JobType():
		return c.updateCore(ctx, model.CoreSingBox, job)
	case model.CoreRealm.JobType():
		return c.updateCore(ctx, model.CoreRealm, job)
	case agentproto.AgentUpdateJob:
		return c.updateAgent(ctx, job)
	default:
		return "unsupported job type", fmt.Errorf("unsupported job type %q", job.Type)
	}
}

func (c *Client) updateCore(ctx context.Context, core model.Core, job agentproto.Job) (string, error) {
	payload, archive, result, err := c.prepareCoreUpdate(ctx, core, job)
	if err != nil {
		return result, err
	}
	defer os.Remove(archive)
	return c.applyCoreUpdate(ctx, core, payload, archive)
}

func (c *Client) prepareCoreUpdate(ctx context.Context, core model.Core, job agentproto.Job) (agentproto.CoreUpdatePayload, string, string, error) {
	var payload agentproto.CoreUpdatePayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		return agentproto.CoreUpdatePayload{}, "", coreResult(core, "", "核心更新请求无效。"), err
	}
	archive, err := c.downloadCore(ctx, core, payload)
	if err != nil {
		return agentproto.CoreUpdatePayload{}, "", coreResult(core, payload.Version, "核心文件下载或校验失败，未替换。"), err
	}
	return payload, archive, "", nil
}

func (c *Client) applyCoreUpdate(ctx context.Context, core model.Core, payload agentproto.CoreUpdatePayload, archive string) (string, error) {
	result := func(message string) string { return coreResult(core, payload.Version, message) }
	if err := applyconfig.UpdateCore(ctx, core, archive, c.applyOptions()); err != nil {
		// Core output may contain protocol secrets; only a fixed summary is reported.
		message := "核心更新失败，请检查该服务器的 Agent 日志。"
		switch {
		case errors.Is(err, applyconfig.ErrCoreRollbackFailed):
			message = "新核心没有正常运行，换回原版本时也出错，请立即检查服务器。"
		case errors.Is(err, applyconfig.ErrCoreRestart):
			message = "新核心没有正常运行，已换回原版本。"
		case errors.Is(err, applyconfig.ErrCoreRejected):
			message = "新版本 sing-box 不接受当前配置，未替换。"
		case errors.Is(err, applyconfig.ErrCoreArchive):
			message = "核心文件下载或校验失败，未替换。"
		}
		return result(message), err
	}
	return result(""), nil
}

func coreResult(core model.Core, version, message string) string {
	data, _ := json.Marshal(map[string]string{"core": string(core), "version": version, "message": message})
	return string(data)
}

// downloadCore fetches the release archive for this Agent's architecture from
// the panel and checks it against the digest in the job.
func (c *Client) downloadCore(ctx context.Context, core model.Core, payload agentproto.CoreUpdatePayload) (string, error) {
	expected := payload.SHA256[runtime.GOARCH]
	if expected == "" {
		return "", fmt.Errorf("no %s archive for %s", core, runtime.GOARCH)
	}
	path := "/api/v1/agent/cores/" + url.PathEscape(string(core)) + "/" +
		url.PathEscape(payload.Version) + "/" + runtime.GOARCH
	return c.downloadToFile(ctx, path, maxCoreArchiveBytes, expected, string(core)+" archive", func() (*os.File, error) {
		return os.CreateTemp(c.config.RuntimeRoot, ".core-*.tar.gz")
	})
}

func (c *Client) effectiveDownloadPolicy() downloadPolicy {
	policy := c.downloads
	if policy.timeout <= 0 {
		policy.timeout = coreDownloadTimeout
	}
	if policy.headerTimeout <= 0 {
		policy.headerTimeout = downloadHeaderTimeout
	}
	if policy.idleTimeout <= 0 {
		policy.idleTimeout = downloadIdleTimeout
	}
	if policy.speedGrace <= 0 {
		policy.speedGrace = downloadSpeedGrace
	}
	if policy.minBytesPerSec <= 0 {
		policy.minBytesPerSec = downloadMinBytesPerSec
	}
	if policy.checkInterval <= 0 {
		policy.checkInterval = downloadCheckInterval
	}
	return policy
}

// downloadClient builds an HTTP client with its own non-pooled Transport so
// large archive transfers cannot share or stall the control-plane connection.
func (c *Client) downloadClient(policy downloadPolicy) (*http.Client, func()) {
	if c.http != nil && c.http.Transport != nil {
		if base, ok := c.http.Transport.(*http.Transport); ok {
			transport := base.Clone()
			transport.DisableKeepAlives = true
			transport.ResponseHeaderTimeout = policy.headerTimeout
			return &http.Client{Transport: transport}, transport.CloseIdleConnections
		}
		return &http.Client{Transport: c.http.Transport}, func() {}
	}
	transport := cloneDefaultTransport()
	transport.DisableKeepAlives = true
	transport.ResponseHeaderTimeout = policy.headerTimeout
	return &http.Client{Transport: transport}, transport.CloseIdleConnections
}

func (c *Client) downloadToFile(ctx context.Context, path string, maxBytes int64, expectedSHA256, label string, create func() (*os.File, error)) (string, error) {
	policy := c.effectiveDownloadPolicy()
	deadline := time.Now().Add(policy.timeout)
	dlCtx, cancelTimeout := context.WithDeadline(ctx, deadline)
	defer cancelTimeout()
	dlCtx, cancelCause := context.WithCancelCause(dlCtx)
	defer cancelCause(nil)

	request, err := c.request(dlCtx, http.MethodGet, path, nil)
	if err != nil {
		return "", err
	}
	httpClient, cleanup := c.downloadClient(policy)
	defer cleanup()
	response, err := httpClient.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", responseError(response)
	}
	file, err := create()
	if err != nil {
		return "", err
	}
	filePath := file.Name()
	hash := sha256.New()
	copyErr := copyMonitoredDownload(dlCtx, cancelCause, io.MultiWriter(file, hash), response.Body, response.ContentLength, maxBytes, deadline, policy)
	closeErr := file.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		os.Remove(filePath)
		return "", err
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != expectedSHA256 {
		os.Remove(filePath)
		return "", fmt.Errorf("%s SHA-256 %s does not match %s", label, actual, expectedSHA256)
	}
	return filePath, nil
}

type progressWriter struct {
	dst                io.Writer
	started            time.Time
	written            atomic.Int64
	lastProgressOffset atomic.Int64
}

func (w *progressWriter) Write(data []byte) (int, error) {
	n, err := w.dst.Write(data)
	if n > 0 {
		w.written.Add(int64(n))
		w.lastProgressOffset.Store(int64(time.Since(w.started)))
	}
	return n, err
}

func copyMonitoredDownload(ctx context.Context, cancelCause context.CancelCauseFunc, dst io.Writer, src io.Reader,
	contentLength, maxBytes int64, deadline time.Time, policy downloadPolicy) error {
	started := time.Now()
	progress := &progressWriter{dst: dst, started: started}

	interval := policy.checkInterval
	if policy.idleTimeout > 0 && policy.idleTimeout/4 < interval {
		interval = max(policy.idleTimeout/4, time.Millisecond)
	}
	if policy.speedGrace > 0 && policy.speedGrace/4 < interval {
		interval = max(policy.speedGrace/4, time.Millisecond)
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				elapsed := now.Sub(started)
				idle := elapsed - time.Duration(progress.lastProgressOffset.Load())
				if policy.idleTimeout > 0 && idle >= policy.idleTimeout {
					cancelCause(fmt.Errorf("download stalled for %s without data", policy.idleTimeout))
					return
				}
				if policy.speedGrace <= 0 || policy.minBytesPerSec <= 0 || elapsed < policy.speedGrace {
					continue
				}
				received := progress.written.Load()
				avgBytesPerSec := float64(received) / elapsed.Seconds()
				if avgBytesPerSec >= float64(policy.minBytesPerSec) {
					continue
				}
				tooSlow := contentLength <= 0
				if contentLength > 0 {
					remainingBytes := contentLength - received
					remainingTime := deadline.Sub(now)
					if remainingBytes > 0 && (avgBytesPerSec <= 0 || remainingTime <= 0 ||
						float64(remainingBytes)/avgBytesPerSec > remainingTime.Seconds()*2) {
						tooSlow = true
					}
				}
				if tooSlow {
					cancelCause(fmt.Errorf("download too slow (%d B/s average after %s)", int64(avgBytesPerSec), elapsed.Round(time.Second)))
					return
				}
			}
		}
	}()

	_, copyErr := io.Copy(progress, io.LimitReader(src, maxBytes))
	close(stop)
	<-done
	if copyErr != nil {
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
			return cause
		}
		return copyErr
	}
	return nil
}

func (c *Client) applyJob(ctx context.Context, job agentproto.Job) (string, error) {
	var payload agentproto.SyncPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		return "invalid desired state", err
	}
	result, err := applyconfig.Apply(ctx, payload, c.applyOptions())
	if err != nil {
		if result.Revision > 0 {
			c.rememberForwards(payload.Forwards)
		}
		data, _ := json.Marshal(map[string]any{"revision": payload.Revision, "message": syncFailureMessage(err)})
		return string(data), err
	}
	c.rememberForwards(payload.Forwards)
	data, _ := json.Marshal(result)
	return string(data), nil
}

// syncFailureMessage maps a local Apply error to a fixed, safe Chinese summary
// without exposing core output or secrets across the control-plane boundary.
func syncFailureMessage(err error) string {
	message := "配置未能应用，请检查该服务器的 Agent 日志。"
	if err == nil {
		return message
	}
	text := err.Error()
	switch {
	case errors.Is(err, applyconfig.ErrRollbackFailed):
		return "新配置激活失败，恢复上一版配置时也出错，请立即检查服务器。"
	case strings.Contains(text, "recover unchanged services"):
		switch {
		case strings.Contains(text, "is not listening on"):
			return "新配置已生效，但有未变动服务的端口未监听成功，可能已被其他程序占用，请检查服务器日志。"
		case strings.Contains(text, "did not stay running"):
			return "新配置已生效，但有未变动服务启动后没有保持运行，请检查服务器日志。"
		default:
			return "新配置已生效，但有未变动服务未能恢复运行，请检查服务器日志。"
		}
	case strings.Contains(text, "sing-box rejected generated configuration"):
		return "核心配置校验失败，未切换到新配置。"
	case strings.Contains(text, "is not listening on"):
		return "新配置的端口没有监听成功，可能已被其他程序占用；Agent 已尝试恢复上一版配置。"
	case strings.Contains(text, "did not stay running"):
		return "服务启动后没有保持运行；Agent 已尝试恢复上一版配置，请检查服务器日志。"
	case strings.Contains(text, "activate generated configuration"):
		return "服务激活失败；Agent 已尝试恢复上一版配置，请检查服务器日志确认恢复结果。"
	case strings.Contains(text, "realm engine requested but binary is unavailable"):
		return "服务器缺少可用的 Realm 引擎，未切换到新配置。"
	default:
		return message
	}
}

func (c *Client) completeJob(ctx context.Context, jobID string, success bool, result string) error {
	baseCtx := ctx
	if baseCtx.Err() != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	reqCtx, cancel := context.WithTimeout(baseCtx, c.effectiveRPCTimeout())
	defer cancel()
	body, _ := json.Marshal(map[string]any{"success": success, "result": result})
	request, err := c.request(reqCtx, http.MethodPost, "/api/v1/agent/jobs/"+url.PathEscape(jobID)+"/complete", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return responseError(response)
	}
	return nil
}

func (c *Client) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.config.PanelURL, "/")+path, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+c.config.AgentToken)
	request.Header.Set("X-Portolan-Server-ID", c.config.ServerID)
	request.Header.Set("User-Agent", "portolan-agent/"+buildinfo.Version)
	if c.metadata == nil {
		c.metadata = &metadataDetector{}
	}
	network := collectNetworkReport(ctx, c.metadata)
	request.Header.Set(publicAddressesHeader, headerList(network.PublicAddresses))
	request.Header.Set(egressFamiliesHeader, headerList(network.EgressFamilies))
	return request, nil
}

func headerList(values []string) string {
	if len(values) == 0 {
		return "none"
	}
	return strings.Join(values, ",")
}

func validatePanelURL(raw string, allowInsecureHTTP bool) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("panel URL is invalid")
	}
	if parsed.Scheme == "https" {
		return nil
	}
	host := parsed.Hostname()
	if parsed.Scheme == "http" && allowInsecureHTTP && (host == "localhost" || host == "127.0.0.1" || host == "::1") {
		return nil
	}
	return errors.New("panel URL must use HTTPS; insecure HTTP is allowed only for loopback testing")
}

// panelError is a request the panel answered with an unexpected status.
type panelError struct {
	Status  int
	message string
}

func (e *panelError) Error() string { return e.message }

func responseError(response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &payload) == nil && payload.Error != "" {
		return &panelError{Status: response.StatusCode, message: fmt.Sprintf("panel returned %s: %s", response.Status, payload.Error)}
	}
	return &panelError{Status: response.StatusCode, message: fmt.Sprintf("panel returned %s", response.Status)}
}

func wait(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func minimumDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
