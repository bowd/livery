package cli

import "testing"

func TestUpdateCommandAndRemovedAliases(t *testing.T) {
	for _, removed := range []string{"update-harnesses", "upgrade-harnesses", "update-skillshare", "upgrade-skillshare"} {
		if rc := Run([]string{removed}); rc != 2 {
			t.Fatalf("expected removed alias %q to exit 2, got %d", removed, rc)
		}
	}
	if rc := Run([]string{"update", "--help"}); rc != 0 {
		t.Fatalf("expected `liv update --help` to exit 0, got %d", rc)
	}
	if rc := Run([]string{"update", "bogus"}); rc != 2 {
		t.Fatalf("expected `liv update bogus` to exit 2, got %d", rc)
	}
}
