//go:build unix

package discovery

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsTrustedBinaryChecksOwnershipPermissionsAndAncestors(t *testing.T) {
	t.Parallel()
	uid := uint32(os.Geteuid())

	newTree := func(t *testing.T) (string, string, string) {
		t.Helper()
		root := filepath.Join(t.TempDir(), "root")
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(binDir, "snell-server")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\necho snell-server v5.0.0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		return root, binDir, bin
	}

	t.Run("accepts regular executable owned by required UID with safe ancestors", func(t *testing.T) {
		root, _, bin := newTree(t)
		if !isTrustedBinary(bin, uid, root) {
			t.Fatalf("isTrustedBinary(%q) = false, want true", bin)
		}
	})

	t.Run("rejects wrong owner", func(t *testing.T) {
		root, _, bin := newTree(t)
		if isTrustedBinary(bin, uid+1, root) {
			t.Fatal("accepted binary owned by unexpected UID")
		}
	})

	t.Run("rejects relative path", func(t *testing.T) {
		root, _, _ := newTree(t)
		if isTrustedBinary("bin/snell-server", uid, root) {
			t.Fatal("accepted relative binary path")
		}
	})

	t.Run("rejects non-executable binary", func(t *testing.T) {
		root, _, bin := newTree(t)
		if err := os.Chmod(bin, 0o644); err != nil {
			t.Fatal(err)
		}
		if isTrustedBinary(bin, uid, root) {
			t.Fatal("accepted non-executable binary")
		}
	})

	t.Run("rejects group-writable and world-writable binaries", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o775, 0o777, 0o757} {
			root, _, bin := newTree(t)
			if err := os.Chmod(bin, mode); err != nil {
				t.Fatal(err)
			}
			if isTrustedBinary(bin, uid, root) {
				t.Fatalf("accepted binary with mode %#o", mode)
			}
		}
	})

	t.Run("rejects symlinked binary", func(t *testing.T) {
		root, binDir, bin := newTree(t)
		link := filepath.Join(binDir, "snell-link")
		if err := os.Symlink(bin, link); err != nil {
			t.Fatal(err)
		}
		if isTrustedBinary(link, uid, root) {
			t.Fatal("accepted symlinked binary")
		}
	})

	t.Run("rejects group-writable and world-writable ancestor directories", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o775, 0o777} {
			root, binDir, bin := newTree(t)
			if err := os.Chmod(binDir, mode); err != nil {
				t.Fatal(err)
			}
			if isTrustedBinary(bin, uid, root) {
				t.Fatalf("accepted binary under parent directory with mode %#o", mode)
			}
		}
	})

	t.Run("rejects symlinked ancestor directory", func(t *testing.T) {
		root, binDir, _ := newTree(t)
		linkDir := filepath.Join(root, "bin-link")
		if err := os.Symlink(binDir, linkDir); err != nil {
			t.Fatal(err)
		}
		if isTrustedBinary(filepath.Join(linkDir, "snell-server"), uid, root) {
			t.Fatal("accepted binary under symlinked ancestor directory")
		}
	})
}

func TestScanSkipsUntrustedAndUnneededSnellBinaries(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "executed")

	writableBin := filepath.Join(dir, "snell-writable")
	script := "#!/bin/sh\necho ran >> " + marker + "\necho 'snell-server v5.0.0'\n"
	if err := os.WriteFile(writableBin, []byte(script), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(writableBin, 0o777); err != nil {
		t.Fatal(err)
	}
	symlinkBin := filepath.Join(dir, "snell-symlink")
	if err := os.Symlink(writableBin, symlinkBin); err != nil {
		t.Fatal(err)
	}

	// Zero Snell config files: never execute any candidate binary.
	_ = Scan(context.Background(), Options{
		Paths:         nil,
		SnellBinaries: []string{symlinkBin, writableBin},
	})
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("Scan executed snell-server binary with no config paths")
	}

	// Snell config with explicit version: never execute any candidate binary.
	explicitConf := filepath.Join(dir, "explicit.conf")
	if err := os.WriteFile(explicitConf, []byte("[snell-server]\nlisten = ::0:60735\npsk = 0123456789abcdef\nversion = 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report := Scan(context.Background(), Options{
		Paths:         []string{explicitConf},
		SnellBinaries: []string{symlinkBin, writableBin},
	})
	if len(report.Items) != 1 || report.Items[0].Snell.Version != 5 {
		t.Fatalf("unexpected report for explicit Snell version: %#v", report)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("Scan executed snell-server binary despite explicit version in config")
	}

	// Snell config lacking version with untrusted binaries: never execute.
	implicitConf1 := filepath.Join(dir, "implicit1.conf")
	if err := os.WriteFile(implicitConf1, []byte("[snell-server]\nlisten = ::0:60736\npsk = 0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report = Scan(context.Background(), Options{
		Paths:         []string{implicitConf1},
		SnellBinaries: []string{symlinkBin, writableBin},
	})
	if len(report.Items) != 0 {
		t.Fatalf("unexpectedly discovered Snell node from untrusted binaries: %#v", report)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("Scan executed untrusted symlink/world-writable snell-server binary")
	}

	// Trusted binary runs lazily at most once across multiple implicit Snell configs.
	trustedRoot := filepath.Join(dir, "trusted")
	if err := os.MkdirAll(trustedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(trustedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	trustedBin := filepath.Join(trustedRoot, "snell-server")
	trustedMarker := filepath.Join(dir, "trusted-runs")
	trustedScript := "#!/bin/sh\necho ran >> " + trustedMarker + "\necho 'snell-server v6.0.0'\n"
	if err := os.WriteFile(trustedBin, []byte(trustedScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(trustedBin, 0o755); err != nil {
		t.Fatal(err)
	}
	implicitConf2 := filepath.Join(dir, "implicit2.conf")
	if err := os.WriteFile(implicitConf2, []byte("[snell-server]\nlisten = ::0:60737\npsk = fedcba9876543210\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	uid := uint32(os.Geteuid())
	previousVerify := verifySnellBinary
	verifySnellBinary = func(path string) bool { return isTrustedBinary(path, uid, trustedRoot) }
	t.Cleanup(func() { verifySnellBinary = previousVerify })

	report = Scan(context.Background(), Options{
		Paths:         []string{implicitConf1, implicitConf2},
		SnellBinaries: []string{symlinkBin, writableBin, trustedBin},
	})
	if len(report.Items) != 2 || report.Items[0].Snell.Version != 6 || report.Items[1].Snell.Version != 6 {
		t.Fatalf("unexpected lazy Snell detection report: %#v", report)
	}
	runs, err := os.ReadFile(trustedMarker)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(runs)), "\n"); len(lines) != 1 {
		t.Fatalf("trusted binary executed %d times, want 1", len(lines))
	}
}
