package semver

import "testing"

func TestVersionCompare(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		a, b Version
		want int
	}{
		{"equal zero", Version{0, 0, 0}, Version{0, 0, 0}, 0},
		{"equal non-zero", Version{1, 14, 2}, Version{1, 14, 2}, 0},
		{"major less", Version{0, 9, 9}, Version{1, 0, 0}, -1},
		{"major greater", Version{2, 0, 0}, Version{1, 99, 99}, 1},
		{"minor less numeric", Version{0, 9, 3}, Version{0, 10, 0}, -1},
		{"minor greater numeric", Version{0, 10, 0}, Version{0, 9, 3}, 1},
		{"patch less", Version{1, 14, 2}, Version{1, 14, 10}, -1},
		{"patch greater", Version{1, 14, 10}, Version{1, 14, 2}, 1},
		{"multi-digit parts", Version{10000, 20000, 30000}, Version{10000, 20000, 29999}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := test.a.Compare(test.b); got != test.want {
				t.Errorf("%v.Compare(%v) = %d, want %d", test.a, test.b, got, test.want)
			}
		})
	}
}

func TestParseVPrefix(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		input  string
		want   Version
		wantOK bool
	}{
		{"v0.2.0", Version{0, 2, 0}, true},
		{"v0.10.3", Version{0, 10, 3}, true},
		{"v12345.67890.11111", Version{12345, 67890, 11111}, true},
		{"v0.2.0-rc.1", Version{0, 2, 0}, true},
		{"v0.2.0+build.5", Version{0, 2, 0}, true},
		{"v0.2.0 trailing", Version{0, 2, 0}, true},
		{"v0.2.0\nv9.9.9", Version{0, 2, 0}, true},
		{"0.2.0", Version{}, false},
		{"dev", Version{}, false},
		{"", Version{}, false},
		{"v0.2", Version{}, false},
		{"v0.2.x", Version{}, false},
		{" v0.2.0", Version{}, false},
		{"v999999999999999999999999.0.0", Version{}, false},
	} {
		got, ok := ParseVPrefix(test.input)
		if ok != test.wantOK || got != test.want {
			t.Errorf("ParseVPrefix(%q) = (%v, %v), want (%v, %v)", test.input, got, ok, test.want, test.wantOK)
		}
	}
}

func TestParseStrictV(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		input  string
		want   Version
		wantOK bool
	}{
		{"v0.3.0", Version{0, 3, 0}, true},
		{"v0.10.0", Version{0, 10, 0}, true},
		{"v9999.9999.9999", Version{9999, 9999, 9999}, true},
		{"v0001.0002.0003", Version{1, 2, 3}, true},
		{"v10000.0.0", Version{}, false},
		{"v0.10000.0", Version{}, false},
		{"v0.0.10000", Version{}, false},
		{"v0.3.0-rc.1", Version{}, false},
		{"v0.3.0; rm -rf /", Version{}, false},
		{"v0.3.0\n", Version{}, false},
		{"v0.3.0\r\n", Version{}, false},
		{"v0.3.0\nv9.9.9", Version{}, false},
		{"0.3.0", Version{}, false},
		{"dev", Version{}, false},
		{"", Version{}, false},
		{"v0.3", Version{}, false},
		{"v0.3.0.1", Version{}, false},
	} {
		got, ok := ParseStrictV(test.input)
		if ok != test.wantOK || got != test.want {
			t.Errorf("ParseStrictV(%q) = (%v, %v), want (%v, %v)", test.input, got, ok, test.want, test.wantOK)
		}
	}
}

func TestParseStable(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		input  string
		want   Version
		wantOK bool
	}{
		{"1.14.2", Version{1, 14, 2}, true},
		{"2.9.6", Version{2, 9, 6}, true},
		{"12345.67890.0", Version{12345, 67890, 0}, true},
		{"v1.14.2", Version{}, false},
		{"1.15.0-alpha.10", Version{}, false},
		{"2.9.2-2", Version{}, false},
		{"1.14.2\n", Version{}, false},
		{"dev", Version{}, false},
		{"", Version{}, false},
		{"1.14", Version{}, false},
		{"999999999999999999999999.0.0", Version{}, false},
	} {
		got, ok := ParseStable(test.input)
		if ok != test.wantOK || got != test.want {
			t.Errorf("ParseStable(%q) = (%v, %v), want (%v, %v)", test.input, got, ok, test.want, test.wantOK)
		}
	}
}

func TestParseUnprefixed(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		input  string
		want   Version
		wantOK bool
	}{
		{"1.14.2", Version{1, 14, 2}, true},
		{"1.15.0-alpha.10", Version{1, 15, 0}, true},
		{"2.9.2-2", Version{2, 9, 2}, true},
		{"12345.67890.1-rc.1", Version{12345, 67890, 1}, true},
		{"v1.14.2", Version{}, false},
		{"1.14.2-", Version{}, false},
		{"1.14.2-rc_1", Version{}, false},
		{"1.14.2+build", Version{}, false},
		{"1.14.2\n", Version{}, false},
		{"1.14.2\n2.0.0", Version{}, false},
		{"dev", Version{}, false},
		{"", Version{}, false},
		{"1.14", Version{}, false},
		{"999999999999999999999999.0.0", Version{}, false},
	} {
		got, ok := ParseUnprefixed(test.input)
		if ok != test.wantOK || got != test.want {
			t.Errorf("ParseUnprefixed(%q) = (%v, %v), want (%v, %v)", test.input, got, ok, test.want, test.wantOK)
		}
	}
}

func TestUnprefixedPrereleaseComparesNumericOnly(t *testing.T) {
	t.Parallel()
	stable, okStable := ParseUnprefixed("1.15.0")
	pre, okPre := ParseUnprefixed("1.15.0-alpha.10")
	if !okStable || !okPre {
		t.Fatalf("ParseUnprefixed failed: stable=%v pre=%v", okStable, okPre)
	}
	if stable.Compare(pre) != 0 {
		t.Errorf("stable.Compare(pre) = %d, want 0", stable.Compare(pre))
	}
}
