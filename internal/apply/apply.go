package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	"github.com/KurisuT7/Portolan/internal/configgen"
	"github.com/KurisuT7/Portolan/internal/model"
)

// ErrRollbackFailed reports that restoring the previous release failed after
// candidate service activation failed.
var ErrRollbackFailed = errors.New("restoring the previous release failed")

var safeID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,96}$`)

type Options struct {
	RuntimeRoot        string
	SingBoxBinary      string
	RealmBinary        string
	SystemctlBinary    string
	SingBoxService     string
	RealmServicePrefix string
	ProcRoot           string
	SkipServiceActions bool
	KeepReleases       int
	RunCommand         func(context.Context, string, ...string) (string, error)
}

type Result struct {
	Revision       int64    `json:"revision"`
	NodeCount      int      `json:"node_count"`
	ForwardCount   int      `json:"forward_count"`
	RealmInstances []string `json:"realm_instances"`
	Reloaded       bool     `json:"reloaded"`
}

func Apply(ctx context.Context, payload agentproto.SyncPayload, options Options) (Result, error) {
	if err := defaultsAndValidate(&options); err != nil {
		return Result{}, err
	}
	if err := validateDesiredState(payload); err != nil {
		return Result{}, err
	}
	releasesRoot := filepath.Join(options.RuntimeRoot, "releases")
	if err := os.MkdirAll(releasesRoot, 0o750); err != nil {
		return Result{}, err
	}
	revisionName := strconv.FormatInt(payload.Revision, 10)
	staging, err := os.MkdirTemp(releasesRoot, revisionName+"-*.tmp")
	if err != nil {
		return Result{}, err
	}
	if err := ensureManagedChild(releasesRoot, staging); err != nil {
		_ = os.RemoveAll(staging)
		return Result{}, err
	}
	keepStaging := false
	defer func() {
		if !keepStaging {
			_ = os.RemoveAll(staging)
		}
	}()
	if err := os.Chmod(staging, 0o750); err != nil {
		return Result{}, err
	}
	if err := writeRelease(staging, payload, options); err != nil {
		return Result{}, err
	}
	if output, err := options.RunCommand(ctx, options.SingBoxBinary, "check",
		"-c", filepath.Join(staging, "sing-box", "00-base.json"),
		"-C", filepath.Join(staging, "sing-box", "conf.d")); err != nil {
		return Result{}, fmt.Errorf("sing-box rejected generated configuration: %w: %s", err, output)
	}
	realmInstances := realmInstanceIDs(payload.Forwards)
	if len(realmInstances) > 0 {
		if _, err := os.Stat(options.RealmBinary); err != nil {
			return Result{}, fmt.Errorf("realm engine requested but binary is unavailable: %w", err)
		}
	}
	release, err := promoteRelease(releasesRoot, revisionName, staging)
	if err != nil {
		return Result{}, err
	}
	keepStaging = true
	previousTarget, err := filepath.EvalSymlinks(filepath.Join(options.RuntimeRoot, "current"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			_ = os.RemoveAll(release)
			return Result{}, err
		}
		previousTarget = ""
	}
	changes, recovers, err := planServices(ctx, options, previousTarget, release)
	if err != nil {
		_ = os.RemoveAll(release)
		return Result{}, err
	}
	if err := switchCurrent(options.RuntimeRoot, release); err != nil {
		_ = os.RemoveAll(release)
		return Result{}, err
	}
	listeners := expectedListeners(options, payload)
	result := Result{Revision: payload.Revision, NodeCount: len(payload.Nodes), ForwardCount: len(payload.Forwards), RealmInstances: realmInstances}
	if !options.SkipServiceActions {
		if err := activateServices(ctx, options, changes, listeners); err != nil {
			// A cancelled apply still needs a bounded opportunity to restore service.
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
			defer cancel()
			rollbackErr := rollback(rollbackCtx, options, previousTarget, changes)
			removeFailedRelease(options.RuntimeRoot, releasesRoot, release)
			activateErr := fmt.Errorf("activate generated configuration: %w", err)
			if rollbackErr != nil {
				return Result{}, errors.Join(activateErr, ErrRollbackFailed, rollbackErr)
			}
			return Result{}, activateErr
		}
		result.Reloaded = len(changes) > 0 || len(recovers) > 0
	}
	pruneReleases(releasesRoot, options.KeepReleases, release, previousTarget)
	if !options.SkipServiceActions && len(recovers) > 0 {
		if err := recoverServices(ctx, options, recovers, listeners); err != nil {
			return result, fmt.Errorf("recover unchanged services: %w", err)
		}
	}
	return result, nil
}

func defaultsAndValidate(options *Options) error {
	options.RuntimeRoot = filepath.Clean(options.RuntimeRoot)
	if options.RuntimeRoot == "." || options.RuntimeRoot == string(filepath.Separator) || options.RuntimeRoot == "" {
		return errors.New("runtime root must be a dedicated absolute directory")
	}
	if !filepath.IsAbs(options.RuntimeRoot) {
		return errors.New("runtime root must be absolute")
	}
	if options.SingBoxBinary == "" {
		options.SingBoxBinary = "/usr/local/lib/portolan/sing-box"
	}
	if options.RealmBinary == "" {
		options.RealmBinary = "/usr/local/lib/portolan/realm"
	}
	if options.SystemctlBinary == "" {
		options.SystemctlBinary = "/usr/bin/systemctl"
	}
	if options.SingBoxService == "" {
		options.SingBoxService = "portolan-sing-box.service"
	}
	if options.RealmServicePrefix == "" {
		options.RealmServicePrefix = "portolan-realm@"
	}
	if options.ProcRoot == "" {
		options.ProcRoot = "/proc"
	}
	if options.KeepReleases < 2 {
		options.KeepReleases = 4
	}
	if options.RunCommand == nil {
		options.RunCommand = command
	}
	return nil
}

func validateDesiredState(payload agentproto.SyncPayload) error {
	if payload.Revision <= 0 {
		return errors.New("desired-state revision is invalid")
	}
	ports := map[uint16]string{}
	for _, node := range payload.Nodes {
		if !safeID.MatchString(node.ID) {
			return fmt.Errorf("node ID %q is unsafe", node.ID)
		}
		if err := node.Validate(); err != nil {
			return fmt.Errorf("node %s: %w", node.ID, err)
		}
		if node.Enabled {
			if owner, exists := ports[node.ListenPort]; exists {
				return fmt.Errorf("listen port %d is shared by %s and node %s", node.ListenPort, owner, node.ID)
			}
			ports[node.ListenPort] = "node " + node.ID
		}
	}
	for _, forward := range payload.Forwards {
		if !safeID.MatchString(forward.ID) {
			return fmt.Errorf("forward ID %q is unsafe", forward.ID)
		}
		if err := forward.Validate(); err != nil {
			return fmt.Errorf("forward %s: %w", forward.ID, err)
		}
		if forward.Enabled {
			if owner, exists := ports[forward.ListenPort]; exists {
				return fmt.Errorf("listen port %d is shared by %s and forward %s", forward.ListenPort, owner, forward.ID)
			}
			ports[forward.ListenPort] = "forward " + forward.ID
		}
	}
	return nil
}

func writeRelease(root string, payload agentproto.SyncPayload, options Options) error {
	singBoxDir := filepath.Join(root, "sing-box")
	confDir := filepath.Join(singBoxDir, "conf.d")
	realmDir := filepath.Join(root, "realm")
	for _, path := range []string{confDir, realmDir} {
		if err := os.MkdirAll(path, 0o750); err != nil {
			return err
		}
	}
	base, err := configgen.BaseConfig()
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(singBoxDir, "00-base.json"), append(base, '\n'), 0o640); err != nil {
		return err
	}
	for _, node := range payload.Nodes {
		if !node.Enabled {
			continue
		}
		data, err := configgen.NodeFragment(node)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(confDir, "10-node-"+node.ID+".json"), append(data, '\n'), 0o640); err != nil {
			return err
		}
	}
	for _, forward := range payload.Forwards {
		if !forward.Enabled {
			continue
		}
		switch forward.Engine {
		case model.ForwardSingBox:
			data, err := configgen.ForwardFragment(forward)
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(confDir, "20-forward-"+forward.ID+".json"), append(data, '\n'), 0o640); err != nil {
				return err
			}
		case model.ForwardRealm:
			data, err := configgen.RealmConfig(forward)
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(realmDir, forward.ID+".toml"), data, 0o640); err != nil {
				return err
			}
		}
	}
	manifest, _ := json.MarshalIndent(map[string]any{"revision": payload.Revision, "nodes": len(payload.Nodes), "forwards": len(payload.Forwards),
		"listeners": expectedListeners(options, payload), "created_at": time.Now().UTC()}, "", "  ")
	return os.WriteFile(filepath.Join(root, "manifest.json"), append(manifest, '\n'), 0o640)
}

func switchCurrent(runtimeRoot, release string) error {
	current := filepath.Join(runtimeRoot, "current")
	next := filepath.Join(runtimeRoot, ".current-next")
	if err := os.Remove(next); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Symlink(release, next); err != nil {
		return err
	}
	// Rename replaces the symlink atomically on the Linux Agent host. There is
	// never a window where current is missing between two rename operations.
	if err := os.Rename(next, current); err != nil {
		_ = os.Remove(next)
		return err
	}
	return nil
}

func realmInstanceIDs(forwards []model.Forward) []string {
	var ids []string
	for _, forward := range forwards {
		if forward.Enabled && forward.Engine == model.ForwardRealm {
			ids = append(ids, forward.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

func command(ctx context.Context, name string, arguments ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, arguments...)
	output, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}

func promoteRelease(releasesRoot, revisionName, staging string) (string, error) {
	for attempt := 0; attempt <= 1000; attempt++ {
		name := revisionName
		if attempt > 0 {
			name = fmt.Sprintf("%s-%d", revisionName, attempt)
		}
		candidate := filepath.Join(releasesRoot, name)
		if err := ensureManagedChild(releasesRoot, candidate); err != nil {
			return "", err
		}
		_, err := os.Lstat(candidate)
		if err == nil {
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err := os.Rename(staging, candidate); err != nil {
			return "", err
		}
		return candidate, nil
	}
	return "", fmt.Errorf("too many existing release directories for revision %s", revisionName)
}

// removeFailedRelease deletes a candidate release directory once it is known
// that the active current symlink does not point to it.
func removeFailedRelease(runtimeRoot, releasesRoot, release string) {
	if ensureManagedChild(releasesRoot, release) != nil {
		return
	}
	current := filepath.Join(runtimeRoot, "current")
	activeTarget, err := filepath.EvalSymlinks(current)
	if err == nil {
		if resolvedRelease, relErr := filepath.EvalSymlinks(release); relErr == nil && samePath(activeTarget, resolvedRelease) {
			return
		}
		if samePath(activeTarget, release) {
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		if raw, linkErr := os.Readlink(current); linkErr == nil && samePath(raw, release) {
			return
		}
		return
	}
	_ = os.RemoveAll(release)
}

func pruneReleases(root string, keep int, protected ...string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	type releaseEntry struct {
		path string
		info fs.FileInfo
	}
	var releases []releaseEntry
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		fullPath := filepath.Join(root, entry.Name())
		if strings.HasSuffix(entry.Name(), ".tmp") {
			if ensureManagedChild(root, fullPath) == nil && !isProtectedPath(fullPath, protected) {
				_ = os.RemoveAll(fullPath)
			}
			continue
		}
		info, err := entry.Info()
		if err == nil {
			releases = append(releases, releaseEntry{path: fullPath, info: info})
		}
	}
	slices.SortFunc(releases, func(a, b releaseEntry) int { return b.info.ModTime().Compare(a.info.ModTime()) })
	for _, entry := range releases[minimum(keep, len(releases)):] {
		if !isProtectedPath(entry.path, protected) {
			_ = os.RemoveAll(entry.path)
		}
	}
}

func isProtectedPath(candidate string, protected []string) bool {
	for _, path := range protected {
		if samePath(candidate, path) {
			return true
		}
	}
	return false
}

func ensureManagedChild(parent, child string) error {
	relative, err := filepath.Rel(parent, child)
	if err != nil || relative == "." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || relative == ".." {
		return errors.New("refusing to modify a path outside the releases directory")
	}
	return nil
}

func samePath(a, b string) bool {
	return b != "" && filepath.Clean(a) == filepath.Clean(b)
}

func minimum(a, b int) int {
	if a < b {
		return a
	}
	return b
}
