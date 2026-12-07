package deployvm

import (
	"context"
	"strings"
	"testing"

	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// TestWalkPlans_WriteRenderIsPortable pins the portable machine-venue `write:` render
// (opencharly/sdk#766, fixed in opencharly/sdk#767) from THIS plugin's entry point: the
// plugin hands its executor straight to kit.WalkPlans, so a `write:` step must reach the
// venue as `umask … && install -d … && cat > … <<'CHARLY_WRITE' && chmod …`, never as
// `install -m… /dev/stdin …`. uutils coreutils (Ubuntu 26.04's default) rejects the
// `/dev/stdin` form with ENOENT whenever the destination file already exists, so a
// re-deploy of the same file dies at the write. Against the pre-bump sdk pin this test
// fails on the `/dev/stdin` idiom.
func TestWalkPlans_WriteRenderIsPortable(t *testing.T) {
	rec := &recordingExec{}
	plans := []spec.InstallPlanView{{
		Steps: []spec.InstallStepView{{
			Kind:      "Op",
			Scope:     spec.ScopeSystem,
			CandyName: "runner",
			Op:        &spec.Op{Write: "/etc/charly/demo.env", Mode: "0644", Content: "A=1\n"},
		}},
	}}
	if _, err := kit.WalkPlans(context.Background(), rec, plans, kit.WalkOpts{}); err != nil {
		t.Fatalf("WalkPlans: %v", err)
	}
	if len(rec.sysScripts) != 1 {
		t.Fatalf("expected one system script, got %d: %v", len(rec.sysScripts), rec.sysScripts)
	}
	got := rec.sysScripts[0]
	if strings.Contains(got, "/dev/stdin") {
		t.Fatalf("write render carries the /dev/stdin idiom: %q", got)
	}
	for _, want := range []string{
		"umask 0077",
		`install -d -m0755 "/etc/charly"`,
		`cat > "/etc/charly/demo.env" <<'CHARLY_WRITE'`,
		`chmod 0644 "/etc/charly/demo.env"`,
		"A=1",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("write render missing %q: %q", want, got)
		}
	}
}
