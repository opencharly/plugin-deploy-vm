package deployvm

import (
	"slices"
	"testing"
)

// The host marshals spec.DeployTargetRebuildOpts in its wire form; the rebuild reads it with the
// same type, so `charly update --build` rebuilds the disk and a check bed's update re-applies as
// the bed's own deploy. Before, the rebuild decoded CamelCase keys the host never writes, so both
// flags were always false.
func TestRebuildReadsTheHostsOptions(t *testing.T) {
	ropts, err := decodeRebuildOpts([]byte(`{"rebuild_image":true,"dev_local_pkg":true}`))
	if err != nil {
		t.Fatalf("decodeRebuildOpts: %v", err)
	}
	if !ropts.RebuildImage || !ropts.DevLocalPkg {
		t.Errorf("decoded %+v, want rebuild_image and dev_local_pkg", ropts)
	}
	if got := rebuildDeployAddArgs("check-cachyos-core", ropts); !slices.Equal(got, []string{"deploy", "add", "check-cachyos-core", "--dev-local-pkg"}) {
		t.Errorf("re-apply = %v, want the bed's deploy add", got)
	}
	op, _ := decodeRebuildOpts(nil)
	if got := rebuildDeployAddArgs("web-vm", op); !slices.Equal(got, []string{"deploy", "add", "web-vm"}) {
		t.Errorf("operator re-apply = %v, want a plain deploy add", got)
	}
}
