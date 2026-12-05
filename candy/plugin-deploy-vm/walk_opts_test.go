package deployvm

import (
	"testing"

	"github.com/opencharly/spec/spec"
)

// The guest walk runs under the deploy's own options, read from the venue the host sends
// (#DeployVenue.opts), so a --dev-local-pkg check bed's LocalPkgInstall step builds the
// in-development package. A venue without options walks with none.
func TestWalkOptsCarriesTheDeploysOptions(t *testing.T) {
	got := walkOpts(spec.DeployVenue{DeployName: "check-cachyos-core", Opts: &spec.LifecycleOpts{DevLocalPkg: true, AllowRepoChanges: true}})
	if !got.Emit.DevLocalPkg || !got.Emit.AllowRepoChanges {
		t.Errorf("walk options = %+v, want the deploy's DevLocalPkg and AllowRepoChanges", got.Emit)
	}
	if none := walkOpts(spec.DeployVenue{DeployName: "x"}); none.Emit != (spec.EmitOpts{}) {
		t.Errorf("a venue without options walked with %+v, want none", none.Emit)
	}
}
