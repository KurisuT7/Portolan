package traffic

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KurisuT7/Portolan/internal/model"
)

// Table is the nftables table that holds the port counters. Its chains only
// count packets: they accept everything and run after the standard filter
// priority, so they never change what other firewall rules decide, and
// packets those rules drop are not counted.
const Table = "portolan"

// ErrNFTMissing reports that the host has no nft command.
var ErrNFTMissing = errors.New("nft command not found")

var (
	tableHandle = regexp.MustCompile(`^table inet ` + Table + ` \{\s*#\s*handle\s+(\d+)`)
	counterHead = regexp.MustCompile(`^counter\s+"?([A-Za-z0-9_]+)"?\s*\{`)
	counterBody = regexp.MustCompile(`\bpackets\s+\d+\s+bytes\s+(\d+)`)
	chainHead   = regexp.MustCompile(`^chain\s+"?([A-Za-z0-9_]+)"?\s*\{`)
)

// Accounting keeps one received and one sent counter per port. Counters are
// named objects, so rewriting the rules keeps their values; they restart from
// zero only when the table is recreated, which changes the reported epoch.
type Accounting struct {
	// Binary is the nft command; empty looks it up in PATH and /usr/sbin.
	Binary string
	// Run executes a command with the given standard input. Tests replace it.
	Run func(ctx context.Context, stdin, name string, args ...string) (string, error)

	mu sync.Mutex
	// active records that this process installed rules that are still in place.
	active bool
	// appliedPorts is the normalized sorted port set currently installed.
	appliedPorts []uint16
	// cachedBinary stores the resolved nft path for cachedBinaryConfig.
	cachedBinary       string
	cachedBinaryConfig string
}

// Counters makes the table count exactly the given ports and returns their
// values with the table's epoch. When the tracked port set is unchanged, it
// reads the table without rewriting rules and self-heals once if another tool
// deleted the table, flushed a chain, or removed a tracked counter.
func (a *Accounting) Counters(ctx context.Context, bootID string, ports []uint16) (string, []model.PortTraffic, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ports = slices.Clone(ports)
	slices.Sort(ports)
	ports = slices.Compact(ports)
	ports = slices.DeleteFunc(ports, func(port uint16) bool { return port == 0 })
	if len(ports) == 0 && !a.active {
		// A host without Portolan ports is left untouched.
		return "", nil, nil
	}
	binary, err := a.binaryLocked()
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if a.active && slices.Equal(a.appliedPorts, ports) {
		output, err := a.run(ctx, "", binary, "-a", "list", "table", "inet", Table)
		if err == nil {
			handle, values, hasRules := parseTable(output)
			counters := extractCounters(ports, values)
			if handle != "" && hasRules && len(counters) == len(ports) {
				return bootID + ":" + handle, counters, nil
			}
		} else if errors.Is(err, os.ErrNotExist) {
			binary, err = a.binaryLocked()
			if err != nil {
				return "", nil, err
			}
		}
		// Self-heal once by reapplying the script and reading the table again.
		a.appliedPorts = nil
	}
	if output, err := a.run(ctx, Script(ports), binary, "-f", "/dev/stdin"); err != nil {
		return "", nil, fmt.Errorf("apply nftables counters: %w: %s", err, strings.TrimSpace(output))
	}
	a.active = len(ports) > 0
	if len(ports) == 0 {
		a.appliedPorts = nil
		return "", nil, nil
	}
	a.appliedPorts = ports
	output, err := a.run(ctx, "", binary, "-a", "list", "table", "inet", Table)
	if err != nil {
		return "", nil, fmt.Errorf("read nftables counters: %w: %s", err, strings.TrimSpace(output))
	}
	handle, values, _ := parseTable(output)
	return bootID + ":" + handle, extractCounters(ports, values), nil
}

func extractCounters(ports []uint16, values map[string]uint64) []model.PortTraffic {
	counters := make([]model.PortTraffic, 0, len(ports))
	for _, port := range ports {
		received, hasReceived := values[counterName("rx", port)]
		sent, hasSent := values[counterName("tx", port)]
		if hasReceived && hasSent {
			counters = append(counters, model.PortTraffic{Port: port, RX: received, TX: sent})
		}
	}
	return counters
}

// Script returns the nft commands that create the table when it is missing,
// add any missing counters and replace the rules. nft applies a script as one
// transaction.
func Script(ports []uint16) string {
	var script strings.Builder
	fmt.Fprintf(&script, "add table inet %s\n", Table)
	for _, hook := range []string{"input", "output"} {
		fmt.Fprintf(&script, "add chain inet %s %s { type filter hook %s priority 10 ; policy accept ; }\n", Table, hook, hook)
	}
	for _, port := range ports {
		fmt.Fprintf(&script, "add counter inet %s %s\n", Table, counterName("rx", port))
		fmt.Fprintf(&script, "add counter inet %s %s\n", Table, counterName("tx", port))
	}
	fmt.Fprintf(&script, "flush chain inet %s input\nflush chain inet %s output\n", Table, Table)
	if len(ports) == 0 {
		return script.String()
	}
	received := counterMap("rx", ports)
	sent := counterMap("tx", ports)
	for _, protocol := range []string{"tcp", "udp"} {
		fmt.Fprintf(&script, "add rule inet %s input counter name %s dport map { %s }\n", Table, protocol, received)
		fmt.Fprintf(&script, "add rule inet %s output counter name %s sport map { %s }\n", Table, protocol, sent)
	}
	return script.String()
}

func counterName(direction string, port uint16) string {
	return direction + "_" + strconv.Itoa(int(port))
}

func counterMap(direction string, ports []uint16) string {
	elements := make([]string, len(ports))
	for index, port := range ports {
		elements[index] = fmt.Sprintf("%d : %q", port, counterName(direction, port))
	}
	return strings.Join(elements, ", ")
}

// parseTable reads the table handle, the byte count of every named counter,
// and whether both input and output chains contain their expected tcp and udp
// counter map rules from `nft -a list table`.
func parseTable(output string) (handle string, counters map[string]uint64, hasRules bool) {
	counters = map[string]uint64{}
	current := ""
	currentChain := ""
	var inputTCP, inputUDP, outputTCP, outputUDP bool
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "}" {
			current = ""
			currentChain = ""
			continue
		}
		if match := tableHandle.FindStringSubmatch(line); match != nil {
			handle = match[1]
			continue
		}
		if match := chainHead.FindStringSubmatch(line); match != nil {
			currentChain = match[1]
			current = ""
			continue
		}
		if currentChain != "" {
			switch currentChain {
			case "input":
				if strings.HasPrefix(line, "counter name tcp dport map") {
					inputTCP = true
				} else if strings.HasPrefix(line, "counter name udp dport map") {
					inputUDP = true
				}
			case "output":
				if strings.HasPrefix(line, "counter name tcp sport map") {
					outputTCP = true
				} else if strings.HasPrefix(line, "counter name udp sport map") {
					outputUDP = true
				}
			}
			continue
		}
		if match := counterHead.FindStringSubmatch(line); match != nil {
			current = match[1]
		}
		if current == "" {
			continue
		}
		if match := counterBody.FindStringSubmatch(line); match != nil {
			if value, err := strconv.ParseUint(match[1], 10, 64); err == nil {
				counters[current] = value
			}
			current = ""
		}
	}
	return handle, counters, inputTCP && inputUDP && outputTCP && outputUDP
}

func (a *Accounting) binary() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.binaryLocked()
}

func (a *Accounting) binaryLocked() (string, error) {
	if a.cachedBinary != "" && a.cachedBinaryConfig == a.Binary {
		return a.cachedBinary, nil
	}
	candidates := []string{a.Binary}
	if a.Binary == "" {
		if path, err := exec.LookPath("nft"); err == nil {
			a.cachedBinary = path
			a.cachedBinaryConfig = a.Binary
			return path, nil
		}
		// systemd services do not always have the sbin directories in PATH.
		candidates = []string{"/usr/sbin/nft", "/sbin/nft"}
	}
	for _, path := range candidates {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			a.cachedBinary = path
			a.cachedBinaryConfig = a.Binary
			return path, nil
		}
	}
	return "", ErrNFTMissing
}

func (a *Accounting) run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	var (
		output string
		err    error
	)
	if a.Run != nil {
		output, err = a.Run(ctx, stdin, name, args...)
	} else {
		command := exec.CommandContext(ctx, name, args...)
		command.Stdin = strings.NewReader(stdin)
		raw, runErr := command.CombinedOutput()
		output, err = string(raw), runErr
	}
	if errors.Is(err, os.ErrNotExist) {
		a.cachedBinary = ""
		a.cachedBinaryConfig = ""
	}
	return output, err
}
