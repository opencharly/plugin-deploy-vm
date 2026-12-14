package deployvm

import (
	"context"
	"slices"
	"testing"

	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// bootExec is a venue whose boot content changes when a named candy's step runs.
type bootExec struct {
	kit.DeployExecutor
	changes map[string]bool
	content int
	events  []string
}

func (e *bootExec) RunCapture(context.Context, string) (string, string, int, error) {
	return []string{"a  /boot/vmlinuz", "b  /boot/vmlinuz", "c  /boot/vmlinuz"}[e.content], "", 0, nil
}

func (e *bootExec) RunHostStep(_ context.Context, step spec.InstallStepView, _ []byte) ([]spec.ReverseOp, error) {
	e.events = append(e.events, step.Kind+":"+step.CandyName)
	if step.Kind != "Reboot" && e.changes[step.CandyName] {
		e.content++
	}
	return nil, nil
}

func plan(candy string, kinds ...string) spec.InstallPlanView {
	p := spec.InstallPlanView{Candy: candy}
	for _, k := range kinds {
		p.Steps = append(p.Steps, spec.InstallStepView{Kind: k, CandyName: candy})
	}
	return p
}

func TestWalkWithBootRestart(t *testing.T) {
	for name, tc := range map[string]struct {
		changes map[string]bool
		plans   []spec.InstallPlanView
		want    []string
	}{
		"unchanged boot content restarts nothing": {
			plans: []spec.InstallPlanView{plan("a", "SystemPackages"), plan("b", "SystemPackages")},
			want:  []string{"SystemPackages:a", "SystemPackages:b"},
		},
		"a changed boot content restarts before the next candy": {
			changes: map[string]bool{"a": true},
			plans:   []spec.InstallPlanView{plan("a", "SystemPackages"), plan("b", "SystemPackages")},
			want:    []string{"SystemPackages:a", "Reboot:a", "SystemPackages:b"},
		},
		"a candy that restarted itself is not restarted twice": {
			changes: map[string]bool{"a": true},
			plans:   []spec.InstallPlanView{plan("a", "SystemPackages", "Reboot")},
			want:    []string{"SystemPackages:a", "Reboot:a"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			exec := &bootExec{changes: tc.changes}
			if _, err := walkWithBootRestart(context.Background(), exec, tc.plans, kit.WalkOpts{}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(exec.events, tc.want) {
				t.Fatalf("host steps = %v, want %v", exec.events, tc.want)
			}
		})
	}
}
