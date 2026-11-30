package fleet

import "testing"

func TestExtractAndCompareSemver(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"2.1.332 (Claude Code)", "2.1.332"},
		{"codex-cli 0.172.0", "0.172.0"},
		{"rust-v0.172.0", "0.172.0"},
		{"1.5.20", "1.5.20"},
		{"skillshare v0.33.0", "0.33.0"},
	}
	for _, tc := range cases {
		if got := ExtractSemver(tc.raw); got != tc.want {
			t.Fatalf("ExtractSemver(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	if CompareSemver("2.1.330", "2.1.332") >= 0 {
		t.Fatal("expected 2.1.330 < 2.1.332")
	}
	if CompareSemver("0.171.0", "0.172.0") >= 0 {
		t.Fatal("expected 0.171.0 < 0.172.0")
	}
	if CompareSemver("2.10.0", "2.9.9") <= 0 {
		t.Fatal("expected 2.10.0 > 2.9.9")
	}
	if CompareSemver("1.5.20", "1.5.20") != 0 {
		t.Fatal("expected 1.5.20 == 1.5.20")
	}
}
