package deployvm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// bootContentScript prints the digest of every file the guest boots from: kernels, initial RAM
// disks and boot-loader configuration. A file it cannot read fails the script.
const bootContentScript = `set -e
s=
[ "$(id -u)" = 0 ] || s='sudo -n'
for d in /boot /efi; do
	if [ -d "$d" ]; then
		$s find "$d" -type f \( -name 'vmlinuz*' -o -name 'vmlinux*' -o -name Image -o -name 'initrd*' \
			-o -name 'initramfs*' -o -name grub.cfg -o -path '*/loader/entries/*.conf' \) -exec sha256sum {} +
	fi
done`

// bootContent is the guest's boot content as sorted `<digest>  <path>` lines.
func bootContent(ctx context.Context, exec kit.DeployExecutor) (string, error) {
	stdout, stderr, exit, err := exec.RunCapture(ctx, bootContentScript)
	if err != nil {
		return "", fmt.Errorf("read the boot content: %w", err)
	}
	if exit != 0 {
		return "", fmt.Errorf("read the boot content: exit %d: %s", exit, strings.TrimSpace(stderr))
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	slices.Sort(lines)
	return strings.Join(lines, "\n"), nil
}

// walkWithBootRestart applies the plans candy by candy and restarts the guest after a candy that
// changed its boot content (DESIGN: a change to the boot content restarts the environment, and no
// action asks for it), so the candies after it run on what they would boot. A plan that carries its
// own Reboot step has restarted already.
func walkWithBootRestart(ctx context.Context, exec kit.DeployExecutor, plans []spec.InstallPlanView, opts kit.WalkOpts) ([]spec.ReverseOp, error) {
	booted, err := bootContent(ctx, exec)
	if err != nil {
		return nil, err
	}
	hostOpts, err := json.Marshal(opts.Emit)
	if err != nil {
		return nil, fmt.Errorf("marshal host-step options: %w", err)
	}
	var reverse []spec.ReverseOp
	for i := range plans {
		ops, err := kit.WalkPlans(ctx, exec, plans[i:i+1], opts)
		if err != nil {
			return nil, err
		}
		reverse = append(reverse, ops...)
		now, err := bootContent(ctx, exec)
		if err != nil {
			return nil, err
		}
		if now == booted {
			continue
		}
		restarted := slices.ContainsFunc(plans[i].Steps, func(s spec.InstallStepView) bool { return s.Kind == "Reboot" })
		if !restarted {
			candy := plans[i].Candy
			if _, err := exec.RunHostStep(ctx, spec.InstallStepView{Kind: "Reboot", CandyName: candy}, hostOpts); err != nil {
				return nil, fmt.Errorf("restart the guest after candy %s changed its boot content: %w", candy, err)
			}
		}
		booted = now
	}
	return reverse, nil
}
