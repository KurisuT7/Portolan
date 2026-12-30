package apply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/KurisuT7/Portolan/internal/agentproto"
	"github.com/KurisuT7/Portolan/internal/model"
)

func TestApplyWritesValidatedVersionedRelease(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "runtime")
	var commandLine string
	payload := agentproto.SyncPayload{Revision: 42, Nodes: []model.Node{{
		ID: "node_1", ServerID: "srv", Name: "secure ss", Protocol: model.ProtocolShadowsocks, ListenPort: 20001, Enabled: true,
		SS: &model.SSSpec{Method: "aes-256-gcm", Password: "a-long-random-password"},
	}}, Forwards: []model.Forward{{
		ID: "fwd_1", IngressServerID: "srv", Name: "edge", ListenPort: 30001, Networks: []string{"tcp", "udp"},
		TargetHost: "198.51.100.8", TargetPort: 20001, Engine: model.ForwardSingBox, Enabled: true,
	}}}
	result, err := Apply(context.Background(), payload, Options{
		RuntimeRoot: root, SingBoxBinary: "sing-box", SkipServiceActions: true,
		RunCommand: func(_ context.Context, name string, arguments ...string) (string, error) {
			commandLine = name + " " + strings.Join(arguments, " ")
			return "", nil
		},
	})
	if err != nil {
		if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "privilege")) {
			t.Skipf("symlink creation is unavailable: %v", err)
		}
		t.Fatal(err)
	}
	if result.NodeCount != 1 || result.ForwardCount != 1 {
		t.Fatalf("unexpected result: %#v", result)
	}
	if !strings.Contains(commandLine, "check -c") || !strings.Contains(commandLine, "-C") {
		t.Fatalf("sing-box check was not run: %s", commandLine)
	}
	current, err := filepath.EvalSymlinks(filepath.Join(root, "current"))
	if err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{"sing-box/00-base.json", "sing-box/conf.d/10-node-node_1.json", "sing-box/conf.d/20-forward-fwd_1.json", "manifest.json"} {
		if _, err := os.Stat(filepath.Join(current, filepath.FromSlash(relative))); err != nil {
			t.Fatalf("missing generated file %s: %v", relative, err)
		}
	}
}

func TestApplyRejectsDuplicatePortsBeforeWriting(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runtime")
	payload := agentproto.SyncPayload{Revision: 7,
		Nodes:    []model.Node{{ID: "node", Name: "node", Protocol: model.ProtocolShadowsocks, ListenPort: 443, Enabled: true, SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret"}}},
		Forwards: []model.Forward{{ID: "forward", Name: "forward", ListenPort: 443, Networks: []string{"tcp"}, TargetHost: "example.com", TargetPort: 443, Engine: model.ForwardSingBox, Enabled: true}},
	}
	_, err := Apply(context.Background(), payload, Options{RuntimeRoot: root, SingBoxBinary: "sing-box", SkipServiceActions: true,
		RunCommand: func(context.Context, string, ...string) (string, error) { return "", nil }})
	if err == nil || !strings.Contains(err.Error(), "shared") {
		t.Fatalf("expected duplicate port error, got %v", err)
	}
}

func TestApplyDecouplesStageOneChangesFromStageTwoRecovery(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runtime")
	realmBin := filepath.Join(t.TempDir(), "realm")
	if err := os.WriteFile(realmBin, nil, 0o755); err != nil {
		t.Fatal(err)
	}

	changed := realmForward("changed", 20001)
	broken := realmForward("broken", 20002)
	down := realmForward("down", 20003)

	procRoot := procFixture(t, []string{"1001", "1002", "1003", "1004", "1005", "1006"}, map[string][]string{
		"tcp6": {
			procNetLine(0, true, 20001, "0A", "1001"),
			procNetLine(1, true, 20002, "0A", "1003"),
			procNetLine(2, true, 20003, "0A", "1005"),
		},
		"udp6": {
			procNetLine(0, true, 20001, "07", "1002"),
			procNetLine(1, true, 20002, "07", "1004"),
			procNetLine(2, true, 20003, "07", "1006"),
		},
	})

	opts := Options{
		RuntimeRoot:   root,
		SingBoxBinary: "sing-box",
		RealmBinary:   realmBin,
		ProcRoot:      procRoot,
		RunCommand:    func(context.Context, string, ...string) (string, error) { return "", nil },
	}
	if err := defaultsAndValidate(&opts); err != nil {
		t.Fatal(err)
	}
	prevRelease := filepath.Join(root, "releases", "1")
	if err := writeRelease(prevRelease, agentproto.SyncPayload{Revision: 1, Forwards: []model.Forward{changed, broken, down}}, opts); err != nil {
		t.Fatal(err)
	}
	if err := switchCurrent(root, prevRelease); err != nil {
		if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "privilege")) {
			t.Skipf("symlink creation is unavailable: %v", err)
		}
		t.Fatal(err)
	}

	var calls []string
	states := map[string]string{
		"portolan-realm@changed.service": runningUnit,
		"portolan-realm@broken.service":  "ActiveState=activating\nSubState=auto-restart\nMainPID=0",
		"portolan-realm@down.service":    "ActiveState=inactive\nSubState=dead\nMainPID=0",
	}
	brokenPostStartShows := 0
	opts.RunCommand = func(_ context.Context, name string, args ...string) (string, error) {
		if name == opts.SingBoxBinary {
			return "", nil
		}
		calls = append(calls, strings.Join(args, " "))
		unit := args[len(args)-1]
		switch args[0] {
		case "show":
			if unit == "portolan-realm@broken.service" && states[unit] == runningUnit {
				brokenPostStartShows++
				if brokenPostStartShows > 1 {
					return "ActiveState=activating\nSubState=auto-restart\nMainPID=0", nil
				}
			}
			return states[unit], nil
		case "stop":
			states[unit] = "ActiveState=inactive\nSubState=dead\nMainPID=0"
			return "", nil
		case "enable":
			states[unit] = runningUnit
			return "", nil
		default:
			return "", nil
		}
	}

	changed.TargetPort = 8443
	result, err := Apply(context.Background(), agentproto.SyncPayload{
		Revision: 2,
		Forwards: []model.Forward{changed, broken, down},
	}, opts)
	if err == nil || !strings.Contains(err.Error(), "recover unchanged services") {
		t.Fatalf("expected stage-2 recovery error, got %v", err)
	}
	if !result.Reloaded {
		t.Fatalf("expected result.Reloaded=true, got %+v", result)
	}
	// Stage 1 must remain committed at revision 2 (no rollback).
	current, evalErr := filepath.EvalSymlinks(filepath.Join(root, "current"))
	if evalErr != nil {
		t.Fatal(evalErr)
	}
	wantRelease, _ := filepath.EvalSymlinks(filepath.Join(root, "releases", "2"))
	if current != wantRelease {
		t.Fatalf("current = %s, want %s (stage-2 recovery must not roll back stage 1)", current, wantRelease)
	}
	if states["portolan-realm@changed.service"] != runningUnit {
		t.Fatalf("changed service did not stay running: %s", states["portolan-realm@changed.service"])
	}
	if states["portolan-realm@down.service"] != runningUnit {
		t.Fatalf("other recovery did not complete: %s", states["portolan-realm@down.service"])
	}
	if states["portolan-realm@broken.service"] != "ActiveState=inactive\nSubState=dead\nMainPID=0" {
		t.Fatalf("broken recovery was not stopped to break crash-loop: %s", states["portolan-realm@broken.service"])
	}
	var changedStarts int
	for _, call := range calls {
		if call == "enable --now portolan-realm@changed.service" {
			changedStarts++
		}
	}
	if changedStarts != 1 {
		t.Fatalf("changed unit was started %d times, want 1 (no rollback restart)", changedStarts)
	}
}

func TestApplySelfHealsDanglingCurrentAndStopsRunningService(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runtime")
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "releases", "missing"), filepath.Join(root, "current")); err != nil {
		if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "privilege")) {
			t.Skipf("symlink creation is unavailable: %v", err)
		}
		t.Fatal(err)
	}
	procRoot := procFixture(t, []string{"1001", "1002"}, map[string][]string{
		"tcp6": {procNetLine(0, true, 20001, "0A", "1001")},
		"udp6": {procNetLine(0, true, 20001, "07", "1002")},
	})
	var calls []string
	payload := agentproto.SyncPayload{
		Revision: 3,
		Nodes: []model.Node{{
			ID: "ss", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 20001, Enabled: true,
			SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret-password"},
		}},
	}
	result, err := Apply(context.Background(), payload, Options{
		RuntimeRoot: root, SingBoxBinary: "sing-box", ProcRoot: procRoot,
		RunCommand: func(_ context.Context, name string, args ...string) (string, error) {
			if name == "sing-box" {
				return "", nil
			}
			calls = append(calls, strings.Join(args, " "))
			if args[0] == "show" {
				return runningUnit, nil
			}
			return "", nil
		},
	})
	if err != nil {
		t.Fatalf("dangling current did not self-heal: %v", err)
	}
	if !result.Reloaded {
		t.Fatalf("expected Reloaded=true, got %+v", result)
	}
	joined := strings.Join(calls, "\n")
	stopIdx := strings.Index(joined, "stop portolan-sing-box.service")
	enableIdx := strings.Index(joined, "enable --now portolan-sing-box.service")
	if stopIdx < 0 || enableIdx < 0 || stopIdx > enableIdx {
		t.Fatalf("active unit was not stopped before enable --now:\n%s", joined)
	}
}

func TestApplyReturnsNonNotExistCurrentSymlinkError(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runtime")
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(root, "current")
	if err := os.Symlink(current, current); err != nil {
		if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "privilege")) {
			t.Skipf("symlink creation is unavailable: %v", err)
		}
		t.Fatal(err)
	}
	payload := agentproto.SyncPayload{
		Revision: 4,
		Nodes: []model.Node{{
			ID: "ss", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 20001, Enabled: true,
			SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret-password"},
		}},
	}
	_, err := Apply(context.Background(), payload, Options{
		RuntimeRoot: root, SingBoxBinary: "sing-box", SkipServiceActions: true,
		RunCommand: func(context.Context, string, ...string) (string, error) { return "", nil },
	})
	if err == nil {
		t.Fatal("expected symlink loop error on current, got nil")
	}
	// Candidate release must be cleaned up when current symlink resolution fails.
	entries, readErr := os.ReadDir(filepath.Join(root, "releases"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("failed apply leaked release entries: %v", entries)
	}
}

func TestApplyReplaysExistingRevisionToSiblingPathAndKeepsPermissions(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "runtime")
	payload := agentproto.SyncPayload{
		Revision: 42,
		Nodes: []model.Node{{
			ID: "node_1", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 20001, Enabled: true,
			SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret-password"},
		}},
	}
	opts := Options{
		RuntimeRoot: root, SingBoxBinary: "sing-box", SkipServiceActions: true,
		RunCommand: func(context.Context, string, ...string) (string, error) { return "", nil },
	}
	if _, err := Apply(context.Background(), payload, opts); err != nil {
		if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "privilege")) {
			t.Skipf("symlink creation is unavailable: %v", err)
		}
		t.Fatal(err)
	}
	firstTarget, err := filepath.EvalSymlinks(filepath.Join(root, "current"))
	if err != nil {
		t.Fatal(err)
	}

	// Replaying the same revision must succeed by promoting to a non-colliding sibling
	// while keeping the previous release directory intact on disk.
	payload.Nodes[0].ListenPort = 20002
	if _, err := Apply(context.Background(), payload, opts); err != nil {
		t.Fatalf("replayed revision failed: %v", err)
	}
	secondTarget, err := filepath.EvalSymlinks(filepath.Join(root, "current"))
	if err != nil {
		t.Fatal(err)
	}
	if secondTarget == firstTarget {
		t.Fatalf("expected replayed revision to promote to sibling directory, both pointed to %s", secondTarget)
	}
	if filepath.Base(secondTarget) != "42-1" {
		t.Fatalf("second release base = %q, want 42-1", filepath.Base(secondTarget))
	}
	if _, err := os.Stat(firstTarget); err != nil {
		t.Fatalf("previous release was disturbed: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(secondTarget)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm&0o750 != 0o750 || perm&0o007 != 0 {
			t.Fatalf("release permissions = %#o, want group-readable 0750", perm)
		}
	}
}

func TestApplyCleansFailedReleasesAndReportsRollbackFailureSentinel(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runtime")
	procRoot := procFixture(t, []string{"1001", "1002"}, map[string][]string{
		"tcp6": {procNetLine(0, true, 20001, "0A", "1001")},
		"udp6": {procNetLine(0, true, 20001, "07", "1002")},
	})
	baseOpts := Options{
		RuntimeRoot: root, SingBoxBinary: "sing-box", ProcRoot: procRoot, KeepReleases: 2,
		RunCommand: func(_ context.Context, name string, args ...string) (string, error) {
			if name == "sing-box" {
				return "", nil
			}
			if args[0] == "show" {
				return runningUnit, nil
			}
			return "", nil
		},
	}

	// Seed two valid releases (1 and 2) plus a stale .tmp directory.
	for _, rev := range []int64{1, 2} {
		p := agentproto.SyncPayload{
			Revision: rev,
			Nodes: []model.Node{{
				ID: "ss", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 20001, Enabled: true,
				SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret-password"},
			}},
		}
		if _, err := Apply(context.Background(), p, Options{
			RuntimeRoot: root, SingBoxBinary: "sing-box", SkipServiceActions: true,
			RunCommand: func(context.Context, string, ...string) (string, error) { return "", nil },
		}); err != nil {
			if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "privilege")) {
				t.Skipf("symlink creation is unavailable: %v", err)
			}
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	staleTmp := filepath.Join(root, "releases", "99-stale.tmp")
	if err := os.MkdirAll(staleTmp, 0o750); err != nil {
		t.Fatal(err)
	}

	// Activation fails on revision 3 (port 20099 not bound), rollback restores revision 2 cleanly.
	prevTimeout := listenTimeout
	prevDelay := settleDelay
	listenTimeout = 10 * time.Millisecond
	settleDelay = time.Millisecond
	t.Cleanup(func() {
		listenTimeout = prevTimeout
		settleDelay = prevDelay
	})

	failingPayload := agentproto.SyncPayload{
		Revision: 3,
		Nodes: []model.Node{{
			ID: "ss", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 20099, Enabled: true,
			SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret-password"},
		}},
	}
	_, err := Apply(context.Background(), failingPayload, baseOpts)
	if err == nil {
		t.Fatal("expected activation error for unbound port")
	}
	if errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("clean rollback unexpectedly wrapped ErrRollbackFailed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "releases", "3")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed candidate release 3 was leaked: %v", statErr)
	}
	current, err := filepath.EvalSymlinks(filepath.Join(root, "current"))
	if err != nil || filepath.Base(current) != "2" {
		t.Fatalf("current after clean rollback = %q err=%v, want release 2", current, err)
	}

	// Now fail rollback as well (systemctl enable fails during rollback) -> ErrRollbackFailed must be joined.
	enableCount := 0
	failRollbackOpts := baseOpts
	failRollbackOpts.RunCommand = func(_ context.Context, name string, args ...string) (string, error) {
		if name == "sing-box" {
			return "", nil
		}
		if args[0] == "enable" {
			enableCount++
			if enableCount == 2 {
				return "rollback start failed", errors.New("exit status 1")
			}
			return "", nil
		}
		if args[0] == "show" {
			return runningUnit, nil
		}
		return "", nil
	}
	_, err = Apply(context.Background(), failingPayload, failRollbackOpts)
	if !errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("failed rollback did not wrap ErrRollbackFailed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "releases", "3")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed candidate release 3 was leaked when current moved back to 2: %v", statErr)
	}

	// Subsequent valid apply prunes stale .tmp directories while retaining valid rollback history.
	goodPayload := agentproto.SyncPayload{
		Revision: 4,
		Nodes: []model.Node{{
			ID: "ss", Name: "ss", Protocol: model.ProtocolShadowsocks, ListenPort: 20001, Enabled: true,
			SS: &model.SSSpec{Method: "aes-256-gcm", Password: "secret-password-2"},
		}},
	}
	if _, err := Apply(context.Background(), goodPayload, baseOpts); err != nil {
		t.Fatalf("valid revision 4 apply failed: %v", err)
	}
	if _, statErr := os.Stat(staleTmp); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("pruneReleases did not remove stale .tmp directory: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, "releases", "2")); statErr != nil {
		t.Fatalf("valid previous release 2 was evicted: %v", statErr)
	}
}
