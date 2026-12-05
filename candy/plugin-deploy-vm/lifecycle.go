package deployvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/sdk/loaderkit"
	"github.com/opencharly/sdk/vmshared"
	pb "github.com/opencharly/spec/proto"
	"github.com/opencharly/spec/spec"
)

// lifecycle.go — the host-side VM venue lifecycle, IMPLEMENTED in the plugin (M4b, clean). The plugin
// runs ON the host (co-located) but out-of-process; it does the WHOLE venue lifecycle itself over
// GENERIC seams — sdk/kit for the ssh-config stanza + guest readiness waits + charly delivery,
// HostBuild("cli") for `charly vm …`, and the reverse channel for guest ops. Core provides ONLY the
// resolved DATA (spec.LifecyclePrepareInput, shipped by the host vm preresolver — the same DATA-seam
// shape as the sanctioned in-core kubernetes/android preresolvers). NO vm lifecycle logic remains in core.

// lifecycleParams are the params the host proxy ships for a vm lifecycle Op. node is the canonical
// Deploy JSON; prepare is the resolved spec.LifecyclePrepareInput (PrepareVenue only); opts is
// polymorphic (LifecycleOpts/DeployTargetLogsOpts/DeployTargetRebuildOpts), decoded per-op.
type lifecycleParams struct {
	Name      string          `json:"name"`
	Dir       string          `json:"dir"`
	Node      json.RawMessage `json:"node"`
	Opts      json.RawMessage `json:"opts"`
	Prepare   json.RawMessage `json:"prepare"`
	KeepImage bool            `json:"keep_image"`
	Cmd       []string        `json:"cmd"`
}

// vmPrepareTargetEntity resolves the prepare-venue entity through the ONE deploy-hop
// chain resolver: a plain kind:vm entity passes through; a deploy (the clone-base bed)
// hops its from: chain to the terminal template. A load failure is a non-hop (the
// direct lookup below surfaces the real error).
func vmPrepareTargetEntity(ctx context.Context, exec *sdk.Executor, dir, name string) string {
	uf, ok, err := loaderkit.LoadUnifiedViaExecutor(ctx, exec, dir)
	if err != nil || !ok || uf == nil {
		return name
	}
	if target, ok := loaderkit.DeployTargetEntity(uf, name); ok {
		return target
	}
	return name
}

// vmPrepareTargetEntityFromUf is the PURE hop decision (the load-seam-free half): given
// the unified file, return the terminal entity (R3 — the ONE resolver; gated).
func vmPrepareTargetEntityFromUf(uf *spec.UnifiedFile, name string) string {
	if target, ok := loaderkit.DeployTargetEntity(uf, name); ok {
		return target
	}
	return name
}

// isLifecycleOp reports whether op is a substrate-lifecycle Op (vs. the OpExecute deploy walk).
func isLifecycleOp(op string) bool {
	switch op {
	case sdk.OpPrepareVenue, sdk.OpArtifactKey, sdk.OpPostApply, sdk.OpTeardownExecutor,
		sdk.OpPostTeardown, sdk.OpStart, sdk.OpStop, sdk.OpStatus, sdk.OpLogs, sdk.OpShell,
		sdk.OpAttach, sdk.OpRebuild:
		return true
	}
	return false
}

// invokeLifecycle handles a vm substrate-lifecycle Op over the reverse channel.
func invokeLifecycle(ctx context.Context, req *pb.InvokeRequest) (*pb.InvokeReply, error) {
	exec, err := sdk.ExecutorFromInvoke(req.GetExecutorBrokerId())
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm %s: executor: %w", req.GetOp(), err)
	}
	var p lifecycleParams
	if err := json.Unmarshal(req.GetParamsJson(), &p); err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm %s: decode params: %w", req.GetOp(), err)
	}
	var host spec.HostEnv
	if err := json.Unmarshal(req.GetEnvJson(), &host); err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm %s: decode host env: %w", req.GetOp(), err)
	}

	switch req.GetOp() {
	case sdk.OpPrepareVenue:
		return vmPrepareVenue(ctx, exec, p, host)
	case sdk.OpPostApply:
		return vmPostApply(ctx, exec, p, host)
	case sdk.OpArtifactKey:
		// Artifacts (+ the k3s ClusterProfile) key by the per-deploy DOMAIN identity (task #18 fix),
		// not the shared entity: several beds may reach one kind:vm ENTITY (e.g. two beds both
		// `from: k3s-vm`), and a shared key let a concurrent second bed's artifact retrieve /
		// kubeconfig-context merge clobber the first — mirrors #33's own disk/ssh per-domain
		// precedent (domainIdentity, the SAME identity the libvirt domain / disk overlay / ssh
		// alias are keyed by). "entity" ships the SHARED kind:vm entity name separately —
		// candy/plugin-kube's k3s_post.go still needs it (a DIFFERENT identity space) to resolve
		// the deploy's authored node through its `from:` ref.
		return marshalReply(map[string]string{"key": "vm:" + domainIdentity(p), "entity": vmEntity(p)})
	case sdk.OpTeardownExecutor:
		return marshalReply(spec.VenueDescriptor{Kind: "ssh", Host: kit.VmSshAlias(domainIdentity(p)), ConnectTimeout: 10})
	case sdk.OpPostTeardown:
		return vmPostTeardown(ctx, exec, p, host)
	case sdk.OpStart:
		return cliOK(vmCli(ctx, exec, false, false, "vm", "start", vmEntity(p), "--domain", domainIdentity(p)))
	case sdk.OpStop:
		return cliOK(vmCli(ctx, exec, false, false, "vm", "stop", vmEntity(p), "--domain", domainIdentity(p)))
	case sdk.OpStatus:
		return vmStatus(ctx, exec, domainIdentity(p))
	case sdk.OpLogs:
		return cliOK(vmCli(ctx, exec, false, false, "vm", "console", vmEntity(p), "--domain", domainIdentity(p)))
	case sdk.OpShell:
		// `charly vm ssh` keys the connection off the managed ssh alias (charly-<domain>), so it takes
		// the DOMAIN IDENTITY as its positional — no --domain flag (it resolves no entity spec).
		return cliOK(vmCli(ctx, exec, false, false, append([]string{"vm", "ssh", domainIdentity(p)}, p.Cmd...)...))
	case sdk.OpAttach:
		return vmAttach(ctx, exec, p)
	case sdk.OpRebuild:
		return vmRebuild(ctx, exec, p)
	}
	return nil, fmt.Errorf("plugin-deploy-vm: unhandled lifecycle op %q", req.GetOp())
}

// vmAttach runs the F12 interactive session (`charly shell <vm-deploy>`) IN the guest: the host serves
// the guest *SSHExecutor (via the vm VenueExecutor) and threads the raw cmd over the wire; the plugin
// derives the in-guest command itself (strings.Join(cmd, " ") — the F12 attach-resolver moved
// plugin-side with the deletion of charly/vm_lifecycle_preresolve.go, K-wave 2 cone CONTESTED, since
// the cmd was already on the wire at unified_targets' dispatch). Empty cmd ⇒ a bare login shell,
// `ssh -t <alias>`. The plugin runs it over exec.RunInteractive, whose SSHExecutor leg wraps it in
// `ssh -t <alias> [script]` with the operator's terminal inherited host-side. The exit round-trips
// as spec.PodExecReply.ExitCode → *sdk.ExitCodeError.
func vmAttach(ctx context.Context, exec *sdk.Executor, p lifecycleParams) (*pb.InvokeReply, error) {
	exit, err := exec.RunInteractive(ctx, strings.Join(p.Cmd, " "))
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm attach: %w", err)
	}
	return marshalReply(spec.PodExecReply{ExitCode: exit})
}

// vmStateBase resolves the root directory for per-VM host state (bed-robustness batch item 6 — the
// CHARLY_VM_STATE_DIR worktree-scoping override, closing the "global ~/.local/share/charly/vm
// non-worktree-scoping footgun"). This out-of-process plugin cannot call vmshared.VmStateRoot()'s
// os.UserHomeDir() fallback path directly and expect it to agree with the HOST's own resolution in
// every deployment topology, so hostHome (spec.HostEnv.Home, resolved authoritatively host-side and
// shipped over the wire) is the fallback base when no override is set — env vars ARE inherited by
// this child process (go-plugin launches it as a subprocess of the invoking charly), so
// CHARLY_VM_STATE_DIR set in the operator's shell is visible here too.
func vmStateBase(hostHome string) string {
	if raw := strings.TrimSpace(os.Getenv(vmshared.VmStateDirEnv)); raw != "" && filepath.IsAbs(raw) {
		return raw
	}
	return filepath.Join(hostHome, ".local", "share", "charly", "vm")
}

// domainIdentity resolves the per-deploy DOMAIN IDENTITY from the deploy name (p.Name) — the token
// the libvirt domain (charly-<identity>), the per-domain disk overlay + state dir, the managed ssh
// alias, and the ssh-port ledger key off. It is DISTINCT from the disk/spec-source ENTITY
// (vmEntity): several beds may share one entity, so keying the domain by the DEPLOY name makes them
// collision-free by construction. The host preresolver derives the SAME value from the SAME deploy
// name via vmshared.VmDomainIdentity, so the domain the two name always agrees.
func domainIdentity(p lifecycleParams) string {
	return vmshared.VmDomainIdentity(p.Name)
}

// vmEntity resolves the kind:vm entity from the shipped node: node.From (the `vm:` cross-ref) wins,
// else a legacy "vm:<name>" deploy-key prefix, else the deploy name.
func vmEntity(p lifecycleParams) string {
	var node spec.Deploy
	_ = json.Unmarshal(p.Node, &node)
	if node.From != "" {
		return string(node.From)
	}
	if strings.HasPrefix(p.Name, "vm:") {
		return strings.TrimPrefix(strings.SplitN(p.Name, "/", 2)[0], "vm:")
	}
	return p.Name
}

// vmPluginCandyRef is the canonical plugin-vm candy ref, used as the S3b lazy-connect ExtraRef so
// a project that vendors candy/plugin-vm nowhere still resolves it (the SAME fallback
// plugin-preempt/plugin-ssh/plugin-substrate use).
func vmPluginCandyRef() string {
	return "@" + spec.DefaultProjectRepo + "/candy/plugin-vm"
}

// vmDomainState is the decoded reply of the vm plugin's internal "domain-state" op — the domain's
// EXISTENCE, RUNNING flag, STATE string, and the TERMINAL `failed` flag. Unlike guest-ping it
// needs NO qemu-guest-agent and NO virtio-serial channel: it is a pure libvirt RPC available for
// EVERY VM deploy from the moment the domain is defined.
type vmDomainState struct {
	Exists  bool   `json:"exists"`
	Running bool   `json:"running"`
	State   string `json:"state"`  // running | shut off | paused | crashed | suspended | absent | unreachable
	Failed  bool   `json:"failed"` // terminal: the domain crashed / shut off / is absent / libvirt unreachable
	Error   string `json:"error,omitempty"`
}

// probeDomainState asks the vm plugin for the domain's state. A package var (test seam, same
// pattern as resolvePriorVmState) so the readiness test stubs the probe instead of needing a live
// domain.
var probeDomainState = func(ctx context.Context, exec *sdk.Executor, domain string) (vmDomainState, error) {
	envJSON, err := json.Marshal(spec.VmPluginEnv{VmOp: "domain-state", VmName: domain})
	if err != nil {
		return vmDomainState{}, err
	}
	out, err := exec.InvokeProvider(ctx, "verb", "libvirt", sdk.OpRun, nil, envJSON, sdk.InvokeProviderOpts{ExtraRef: vmPluginCandyRef()})
	if err != nil {
		return vmDomainState{}, err
	}
	var st vmDomainState
	if uerr := json.Unmarshal(out, &st); uerr != nil {
		return vmDomainState{}, uerr
	}
	return st, nil
}

// ensureDomainBootable is the FIRST prepare-venue readiness step: it makes ONE domain-state probe
// and hard-fails a TERMINAL domain (crashed / shut off / absent / libvirt unreachable) in
// milliseconds, instead of letting the later sshd wait burn its whole readiness cap on a domain
// that can never become ready. That early abort is the entire value the gate adds.
//
// IT MUST NOT WAIT ON THE QEMU-GUEST-AGENT, and that is the defect this replaces (RCA
// 2026.261.0728). The previous gate polled the guest agent to readiness — but the agent is
// installed by a CANDY APPLIED LATER IN THE SAME DEPLOY (`omarchy-eval-record` runs
// `pacman -S qemu-guest-agent` during deploy-add, AFTER prepare-venue). So on a fresh ISO install
// the agent is absent for the entire prepare-venue phase and can never answer: the poll could not
// distinguish "agent not yet connected because the OS is still booting" from "agent never
// installed in this phase", retried to the 30-minute absolute cap, and failed every first
// provision. prepare-venue may rely ONLY on signals available BEFORE any candy is applied: the
// libvirt domain state (this probe) and, after the ISO SSH bootstrap, sshd (the wait below). The
// agent is a consequence of installing candy, never a pre-deploy readiness prerequisite.
//
// A probe that could not be MADE (the vm plugin unconnectable, the `domain-state` op absent, an
// RPC error) is a HARNESS failure — surfaced with its cause, never masked as "still booting".
func ensureDomainBootable(ctx context.Context, exec *sdk.Executor, domain string) error {
	st, err := probeDomainState(ctx, exec, domain)
	if err != nil {
		return fmt.Errorf("domain-state probe could not reach the vm plugin (domain %q): %w", domain, err)
	}
	if st.Failed || st.State == "absent" || st.State == "unreachable" || st.State == "crashed" || st.State == "shut off" {
		return fmt.Errorf("domain %q is %s — it cannot become ready", domain, st.State)
	}
	return nil
}

// vmCli asks the HOST to run `charly <argv>` via the generic "cli" host-builder (the vm analog of
// pod's podCli). capture returns stdout; bestEffort swallows a non-zero exit.
func vmCli(ctx context.Context, exec *sdk.Executor, capture, bestEffort bool, argv ...string) (spec.CliReply, error) {
	reqJSON, err := json.Marshal(spec.CliRequest{Argv: argv, Capture: capture, BestEffort: bestEffort})
	if err != nil {
		return spec.CliReply{}, err
	}
	resJSON, err := exec.HostBuild(ctx, "cli", reqJSON)
	if err != nil {
		return spec.CliReply{}, err
	}
	var r spec.CliReply
	if uerr := json.Unmarshal(resJSON, &r); uerr != nil {
		return spec.CliReply{}, uerr
	}
	if r.Error != "" {
		return r, fmt.Errorf("charly %s: %s", strings.Join(argv, " "), r.Error)
	}
	return r, nil
}

// vmEntityForPrepare resolves the kind:vm ENTITY (the disk/spec source) for an Add/PrepareVenue:
// node.From (the `vm:` cross-ref) wins; else a legacy "vm:<name>" deploy-key prefix; else the leaf
// of a nested dotted path (stack.myvm -> myvm); else an error — no silent fallback to the raw
// name, unlike the lifecycle-op helper vmEntity (Start/Stop/Status/... tolerate a same-as-entity
// deploy name; PrepareVenue must resolve the REAL entity to LoadUnified-side-resolve its VmSpec).
// Ported verbatim from the deleted charly/vm_lifecycle_preresolve.go's vmEntityForAdd (FINAL/K5
// unit 6a, M4b vm-preresolve-body move) — the plugin now owns PrepareVenue's own entity
// resolution instead of receiving it host-precomputed via the deleted lifecyclePrepareHook.
func vmEntityForPrepare(node *spec.Deploy, name string) (string, error) {
	if node != nil && node.From != "" {
		return string(node.From), nil
	}
	if strings.HasPrefix(name, "vm:") {
		rest := strings.TrimPrefix(name, "vm:")
		if rest == "" {
			return "", fmt.Errorf("vm deploy %q: missing vm-name portion", name)
		}
		if before, _, ok := strings.Cut(rest, "/"); ok {
			return before, nil
		}
		return rest, nil
	}
	if idx := strings.LastIndexByte(name, '.'); idx >= 0 {
		return name[idx+1:], nil
	}
	return "", fmt.Errorf("vm deploy %q: no `vm:` cross-ref and key is not a legacy vm:<name> form", name)
}

// resolvePriorVmState reads a domain's persisted VmDeployState (instance-id, disk path)
// PLUGIN-SIDE via loaderkit.ResolveVmStateViaExecutor (K-wave 2 cone R2 bank D — the
// "config-resolve" HostBuild seam is DELETED). A package var (test seam, same pattern as
// resolveVmEntityForForwards in candy/plugin-kube) so the vmPrepareVenue + ephemeral-teardown
// tests stub the read directly instead of faking the multi-leg loader path
// (LoadUnifiedViaExecutor dispatches loader-threaded/-bootstrap/-walk/-materialize). The regression
// it guards is severe: candy/plugin-deploy-vm runs out-of-process, so a direct
// deploykit.LoadDeployConfigForRead call here (the pre-fix shape) NEVER touches the executor at
// all and ALWAYS silently returns an empty state — every domain looked "never created before,"
// discarding+re-creating the per-domain disk overlay on EVERY `charly deploy add vm:<name>`, even
// for an already-running VM.
var resolvePriorVmState = func(ctx context.Context, exec *sdk.Executor, domainID string) (*spec.VmDeployState, error) {
	return loaderkit.ResolveVmStateViaExecutor(ctx, exec, domainID)
}

// loadVmHostDeployConfig is the per-host local-document read resolveRecordedPublication uses: the
// one plugin-side reader every deploy plugin uses. A package var so a test can stand in a recorded
// document without the host loader behind a reverse channel.
var loadVmHostDeployConfig = loaderkit.LoadHostDeployConfigViaExecutor

// errNoSshPublication refuses a vm deploy whose ssh port nothing can realize: no recorded `ssh`
// publication, and no auto-boot `vm create` to realize one.
var errNoSshPublication = errors.New("has no recorded ssh publication and auto-boot is disabled")

// vmSshPortPlan decides prepare-venue's ssh port from the deployment's recorded publications
// (D-PUB-3): a recorded `ssh` publication is used as is; with none, auto-boot's `vm create`
// realizes it (deferToAutoBoot); with none and no auto-boot, the deploy is refused. A dry run
// neither defers nor refuses.
func vmSshPortPlan(recorded map[string]spec.PublicationRecord, willAutoBoot, dryRun bool) (sshPort int, deferToAutoBoot bool, err error) {
	sshPort = recorded["ssh"].Port
	if sshPort != 0 {
		return sshPort, false, nil
	}
	if willAutoBoot {
		return 0, true, nil
	}
	if !dryRun {
		return 0, false, errNoSshPublication
	}
	return 0, false, nil
}

// resolveRecordedPublication reads a domain's realized publications (D-PUB-3) — the per-host
// entry's `publication` record, written by `vm create` (plugin-vm's realizeVmPublications, the ONE
// writer) — PLUGIN-SIDE through the same loader-backed read as resolvePriorVmState, for the same
// reason (this plugin is out-of-process). Its decision is vmSshPortPlan (tested); this is the read.
func resolveRecordedPublication(ctx context.Context, exec *sdk.Executor, domainID string) (map[string]spec.PublicationRecord, error) {
	dc, err := loadVmHostDeployConfig(ctx, exec)
	if err != nil {
		return nil, err
	}
	entry, _ := dc.LookupKey(domainID)
	return entry.Publication, nil
}

// dispatchVmEphemeralTeardown runs the vm ephemeral-lifecycle teardown (F6 vm-lifecycle move,
// coneB-vmlifecycle — formerly a host-side pre-dispatch hook, charly/vm_lifecycle_preresolve.go's
// vmLifecyclePostTeardown; the "un-importable by the plugin" framing that file's header used to
// carry was stale — the actual teardown WORK (systemd transient timers, libvirt snapshot
// refcounts) was already 100% plugin-side in candy/plugin-fleet's teardownEphemeral, reached over
// OpEphemeralTeardown). The persisted VmState (including the runtime Ephemeral record) is read via
// the SAME plugin-side read vmPrepareVenue uses (resolvePriorVmState →
// loaderkit.ResolveVmStateViaExecutor, the config-resolve seam is DELETED) rather than a direct
// deploykit.LoadDeployConfigForRead call — this plugin runs out-of-process, so a direct call would
// silently see no DeployStateHost and always return nil (see resolvePriorVmState's own doc for the
// exact regression that caused). A no-op when the domain was never marked ephemeral. Best-effort:
// a teardown-dispatch failure is a warning, never a hard failure of the whole Del (matching the
// pre-move host hook's own best-effort contract, unified_targets.go's former lifecyclePostTeardownHook
// call site). Pulled out of vmPostTeardown as its own function purely for testability, mirroring
// resolvePriorVmState's own extraction rationale.
func dispatchVmEphemeralTeardown(ctx context.Context, exec *sdk.Executor, p lifecycleParams, domain string) error {
	prior, err := resolvePriorVmState(ctx, exec, domain)
	if err != nil {
		fmt.Fprintf(os.Stderr, "note: vm ephemeral-teardown: resolving persisted state: %v\n", err)
		return nil
	}
	if prior == nil || prior.Ephemeral == nil {
		return nil
	}
	var node spec.Deploy
	if err := json.Unmarshal(p.Node, &node); err != nil {
		return fmt.Errorf("plugin-deploy-vm post-teardown: decode node: %w", err)
	}
	node.VmState = prior
	reqJSON, err := json.Marshal(spec.EphemeralTeardownRequest{Name: p.Name, Node: &node})
	if err != nil {
		return fmt.Errorf("plugin-deploy-vm post-teardown: marshal ephemeral-teardown request: %w", err)
	}
	if _, err := exec.InvokeProvider(ctx, "command", "deploy", sdk.OpEphemeralTeardown, reqJSON, nil, sdk.InvokeProviderOpts{}); err != nil {
		fmt.Fprintf(os.Stderr, "warning: vm ephemeral-teardown: %v\n", err)
	}
	return nil
}

// dispatchVmEphemeralRegister runs the vm ephemeral-lifecycle Add-time registration by Invoking
// command:deploy's OpEphemeralRegister DIRECTLY over the peer reverse channel — the exact mirror of
// dispatchVmEphemeralTeardown (its OpEphemeralTeardown twin). The registration BODY (systemd
// transient timer + parent-detection) lives 100% plugin-side in candy/plugin-fleet's
// registerEphemeral, which reaches the host over ITS OWN reverse channel — so no core dispatch hop
// is needed (this replaces the retired charly/ephemeral_dispatch.go + charly/host_build_ephemeral_register.go
// "ephemeral-register" HostBuild seam, which only wrapped this same InvokeProvider behind a host round-trip).
// A no-op when the node was never marked ephemeral. RCA #5 error classification, ported verbatim from
// the deleted host-side registerEphemeralIfMarked: an ordinary registration condition (e.g. systemd-run
// missing) stays a soft, logged warning; a PANIC-CLASS error (sdk.EphemeralPanicMarker — plugin-fleet's
// recoverEphemeralOpPanic) is returned to FAIL the whole Add ("a panicking registration must fail the
// add, not vanish"). Pod/kubernetes never reach it today (tracked to the bed-robustness batch; validate_ephemeral.go
// makes the gap LOUD at load).
func dispatchVmEphemeralRegister(ctx context.Context, exec *sdk.Executor, name string, node *spec.Deploy) error {
	if node == nil || !node.IsEphemeral() {
		return nil
	}
	reqJSON, err := json.Marshal(spec.EphemeralRegisterRequest{Name: name, Node: node})
	if err != nil {
		return fmt.Errorf("marshal ephemeral-register request: %w", err)
	}
	_, regErr := exec.InvokeProvider(ctx, "command", "deploy", sdk.OpEphemeralRegister, reqJSON, nil, sdk.InvokeProviderOpts{})
	if regErr == nil {
		return nil
	}
	if isEphemeralPanicError(regErr) {
		return fmt.Errorf("ephemeral lifecycle registration: %w", regErr)
	}
	fmt.Fprintf(os.Stderr, "warning: ephemeral lifecycle registration: %v\n", regErr)
	return nil
}

// isEphemeralPanicError reports whether err was converted from a recovered panic (carries
// sdk.EphemeralPanicMarker — candy/plugin-fleet's recoverEphemeralOpPanic) rather than an ordinary
// registration condition. Ported verbatim from the deleted charly/host_build_ephemeral_register.go
// (extracted as its own pure function purely for testability). A panic-class error is FATAL to the
// Add; an ordinary condition is a soft warning (RCA #5).
func isEphemeralPanicError(err error) bool {
	return err != nil && strings.Contains(err.Error(), sdk.EphemeralPanicMarker)
}

// vmPrepareVenue runs the FULL host-side VM preflight itself (ssh-config stanza, auto-boot, guest
// readiness waits, charly delivery) over generic seams, and returns the guest SSH venue descriptor +
// the VmDeployState patch the host persists. RESOLVES its own LifecyclePrepareInput (FINAL/K5 unit
// 6a, M4b): the deleted lifecyclePrepareHook host indirection is gone — the plugin ALREADY owns
// OpPrepareVenue (it is the Lifecycle:true substrate), so it self-loads the project + resolves the
// vmSpec itself via loaderkit.ResolveVmEntityViaExecutor (K-wave W3a A3-phase-2, unblocked by W1's
// LoadUnifiedViaExecutor — the former "deploy-entity-resolve" HostBuild seam round-trip is deleted)
// and resolves sshPort/stateDir/SSHUser/PriorState directly — all pure sdk/deploykit + sdk/kit +
// sdk/vmshared + sdk/loaderkit, no core-only coupling. The ephemeral-registration Add-time side effect (systemd
// transient timer + panic-vs-warning classification, RCA #5) is dispatched to command:deploy's
// OpEphemeralRegister DIRECTLY via dispatchVmEphemeralRegister (the mirror of the teardown twin) —
// no core hop; the registration BODY + its host reverse-channel access live in plugin-fleet.
func vmPrepareVenue(ctx context.Context, exec *sdk.Executor, p lifecycleParams, host spec.HostEnv) (*pb.InvokeReply, error) {
	var node spec.Deploy
	if err := json.Unmarshal(p.Node, &node); err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: decode node: %w", err)
	}

	entity, err := vmEntityForPrepare(&node, p.Name)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: %w", err)
	}
	// The from: name:tag deploy-hop (Phase 3): the derived entity may be the clone-base BED
	// (a deploy whose from: names the terminal kind:vm template). Resolve the chain via the
	// ONE resolver (loaderkit.DeployTargetEntity) before the direct lookup.
	if target := vmPrepareTargetEntity(ctx, exec, p.Dir, entity); target != entity {
		entity = target
	}
	domainID := domainIdentity(p)

	// Ephemeral lifecycle registration — FIRST action, matching the deleted host-side
	// vmLifecyclePrepare's own ordering. Invokes command:deploy's OpEphemeralRegister DIRECTLY (the
	// mirror of dispatchVmEphemeralTeardown), consuming the MERGED node (never a charly.yml re-read).
	// A panic-class error (RCA #5) fails the whole vm Add; an ordinary condition is a soft warning.
	if err := dispatchVmEphemeralRegister(ctx, exec, p.Name, &node); err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: %w", err)
	}

	vmPtr, err := loaderkit.ResolveVmEntityViaExecutor(ctx, exec, p.Dir, entity)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: resolve vm entity %q: %w", entity, err)
	}
	if vmPtr == nil {
		return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: kind:vm entity %q resolved to an empty value", entity)
	}
	vm := *vmPtr

	// Prior runtime state (instance-id, disk path) for idempotent reuse decisions — read
	// PLUGIN-SIDE via resolvePriorVmState → loaderkit.ResolveVmStateViaExecutor (bed-robustness
	// batch item 5's placement-dependent silent-no-op class; the config-resolve HostBuild seam is
	// DELETED, K-wave 2 cone R2 bank D), NOT a direct deploykit.LoadDeployConfigForRead call. This
	// plugin runs out-of-process (it is NOT in go.work's compiled_plugins list), so
	// deploykit.DeployStateHost — the package var charly's core registers ONLY inside ITS OWN
	// process at init — is NEVER registered in THIS process: a direct LoadDeployConfigForRead call
	// here silently, ERRORLESSLY returns an EMPTY DeployConfig on every single invocation
	// (LoadDeployConfig's `if DeployStateHost == nil { return nil, nil }` fast path), so `prior`
	// was ALWAYS nil and the domain was treated as "never created before" on EVERY prepare-venue
	// call — discarding and RE-CREATING the per-domain disk overlay on every ordinary
	// `charly deploy add vm:<name>`, silently wiping guest state. The loaderkit reader crosses
	// back into the HOST loader regardless of this plugin's own placement.
	prior, err := resolvePriorVmState(ctx, exec, domainID)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: resolve prior deploy state: %w", err)
	}
	// The guest's ssh host port is the deployment's `ssh` publication (D-PUB-3). `vm create`
	// (plugin-vm's realizeVmPublications, through the ONE sdk resolver under the deploy-config
	// lock) is its SOLE realizer and recorder — the "ONE writer, ONE key" invariant this plugin's
	// PrepareVenueReply.State omission documents below — so this function only READS the record.
	// With no record yet, the port is unknown until auto-boot's `vm create` realizes it, so the
	// pre-boot stanza write and reachability probe are skipped and `vm create`'s own
	// publishVmSshAlias is the ONE stanza writer (WaitForSSH below resolves purely via the
	// ssh-config ALIAS, never a cached port number). With no record and no auto-boot, nothing can
	// realize the port, so the deploy is refused rather than guess one.
	recorded, err := resolveRecordedPublication(ctx, exec, domainID)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: resolve recorded publications: %w", err)
	}
	var opts spec.LifecycleOpts
	if len(p.Opts) > 0 {
		if err := json.Unmarshal(p.Opts, &opts); err != nil {
			return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: decode opts: %w", err)
		}
	}
	willAutoBoot := !opts.DryRun && os.Getenv("CHARLY_DEPLOY_NO_AUTOBOOT") == ""
	sshPort, deferToAutoBoot, err := vmSshPortPlan(recorded, willAutoBoot, opts.DryRun)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: vm deploy %q %w — run `charly vm create %s --domain %s` first", domainID, err, entity, domainIdentity(p))
	}
	// Set when auto-boot actually ran `vm create`, which publishes the ssh stanza itself.
	createdByAutoBoot := false

	stateDir := filepath.Join(vmStateBase(host.Home), "charly-"+domainID)
	in := spec.LifecyclePrepareInput{
		Entity:         entity,
		VM:             &vm,
		SSHUser:        vmshared.ResolveCloudInitSSHUser(&vm),
		Publication:    recorded,
		Alias:          kit.VmSshAlias(domainID),
		SSHKeyPath:     filepath.Join(stateDir, "id_ed25519"),
		KnownHostsPath: knownHostsPathFor(vm.Source.Kind, stateDir),
		StateDir:       stateDir,
		PriorState:     prior,
	}
	if in.VM == nil {
		return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: no resolved VmSpec in prepare input")
	}

	// (b) auto-boot: TCP-probe the SSH port; if unreachable, `charly vm build` + `charly vm create`
	// via the cli seam. Skipped on DryRun / when CHARLY_DEPLOY_NO_AUTOBOOT is set. On a fresh domain
	// (deferToAutoBoot) the port is not yet known — obviously unreachable — so the dial probe is
	// skipped and auto-boot runs unconditionally; `vm create` performs the ONE ssh-port allocation.
	if willAutoBoot {
		reachable := false
		addr := fmt.Sprintf("127.0.0.1:%d", sshPort)
		if !deferToAutoBoot {
			if conn, derr := net.DialTimeout("tcp", addr, 2*time.Second); derr == nil {
				reachable = true
				_ = conn.Close()
			}
		}
		if !reachable {
			fmt.Fprintf(os.Stderr, "VM %q not reachable on %s — auto-booting via charly vm build/create...\n", in.Entity, addr)
			// build the shared ENTITY base disk; create this DEPLOY's own domain (--domain) — a
			// per-domain overlay + state so sibling beds sharing the entity never collide.
			if _, err := vmCli(ctx, exec, false, false, "vm", "build", in.Entity); err != nil {
				return nil, fmt.Errorf("auto-boot build %s: %w", in.Entity, err)
			}
			if _, err := vmCli(ctx, exec, false, false, "vm", "create", in.Entity, "--domain", domainIdentity(p)); err != nil {
				return nil, fmt.Errorf("auto-boot create %s: %w", in.Entity, err)
			}
			createdByAutoBoot = true
		}
	}

	// (b2) publish the managed ssh-config Host stanza + the Include line — but ONLY when `vm create`
	// did not already do it.
	//
	// `vm create` publishes this stanza itself, and it is the AUTHORITY on its contents: it owns the
	// per-domain state dir, the allocated port, and the source-kind-dependent known-hosts policy (an
	// installer-ISO guest must record NO host key, because it changes SSH host identity exactly once
	// when it reboots out of the live installer, and a key recorded before that makes it permanently
	// unreachable). This function knows none of that.
	//
	// It used to write unconditionally whenever a port was already persisted, which is EVERY REBUILD
	// — so on a rebuild it ran after `vm create` and silently replaced a correct stanza with one that
	// records a host key again. The guest then became unreachable a few minutes later and the
	// readiness gate below burned its whole cap. Measured on check-omarchy-iso-vm: the first add
	// passed 13/13 and the rebuild in the SAME run failed after 13m11s.
	//
	// The old skip (deferToAutoBoot) conflated two different questions — "who ALLOCATES the port"
	// and "who WRITES the stanza". Only the first depends on whether a port is persisted.
	if shouldPublishStanza(sshPort, deferToAutoBoot, createdByAutoBoot) {
		if err := kit.WriteVmSshStanza(host.Home, kit.VmSshStanza{
			Alias:          in.Alias,
			Hostname:       "127.0.0.1",
			Port:           sshPort,
			User:           in.SSHUser,
			IdentityFile:   in.SSHKeyPath,
			KnownHostsFile: in.KnownHostsPath,
		}); err != nil {
			return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: publish ssh-config stanza: %w", err)
		}
	}
	// The Include line is idempotent and must exist on every path, including the one where `vm
	// create` owns the stanza.
	if err := kit.EnsureSshConfigInclude(host.Home); err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: ensure ssh-config include: %w", err)
	}

	// (c) guest-readiness waits over the host ssh surface (BEFORE the reverse channel serves a guest
	// executor — WaitForSSH must poll a possibly-not-up sshd). The managed alias supplies user/port/key.
	ssh := kit.SSHArgs{Host: in.Alias, ConnectTimeout: 10}
	// Inject the readiness-configured poll into kit's WaitFor* (kit is stdlib-only and cannot own the
	// readiness/poll subsystem; the plugin legitimately imports vmshared, so it wraps pollUntil + the
	// resolved remote bounds). vmshared.ResolveReadiness(nil) reads the host-threaded CHARLY_READINESS_* env.
	rr, _ := vmshared.ResolveReadiness(nil)
	poll := func(label string) kit.PollFunc {
		return func(pctx context.Context, cond kit.PollCond) error {
			return vmshared.PollUntil(pctx, rr.WaitCapped(label, vmshared.PollRemote, 0), vmshared.PollCondition(cond))
		}
	}
	var notes []string
	if !opts.DryRun {
		// (c0) DOMAIN-STATE PREFLIGHT — the FIRST readiness step, and the ONLY boot signal
		// available before any candy is applied. It makes ONE pure-libvirt RPC and hard-fails
		// a TERMINAL domain (crashed / shut off / absent / libvirt unreachable) in
		// milliseconds, so a dead domain is diagnosed at once instead of burning the sshd
		// wait's whole readiness cap. It does NOT gate on the qemu-guest-agent: that agent is
		// installed by a candy applied LATER in this same deploy, so on a fresh ISO install it
		// is absent for the entire prepare-venue phase and a guest-agent poll could never
		// succeed (RCA 2026.261.0728 — the prior agent gate retried to the 30m cap and failed
		// every first provision). in.Alias IS the libvirt domain name (kit.VmSshAlias(domainID)
		// == "charly-"+domainID); do NOT re-prefix it.
		fmt.Fprintf(os.Stderr, "Checking the domain state on %s...\n", in.Alias)
		if err := ensureDomainBootable(ctx, exec, in.Alias); err != nil {
			return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: domain-state preflight: %w", err)
		}
		// An ISO-installed guest reaches the greeter with sshd INACTIVE and the firewall port
		// closed (the manual's authorized_keys -> sshd/firewall promise is not delivered by
		// the 4.0.1 install path — measured). Establish reachability FIRST via the console,
		// exactly what omarchy's own harness (omarchy-iso-test bootstrap_ssh) does; this is
		// idempotent and skips when SSH already works (the manual path intact).
		if in.VM != nil && in.VM.Source.Kind == "iso" {
			keySource := "generate"
			if in.VM.SSH != nil && in.VM.SSH.KeySource != "" {
				keySource = in.VM.SSH.KeySource
			}
			console := &VirshConsoleRunner{LibvirtURI: "qemu:///session", Domain: "charly-" + in.Alias}
			if note, err := EnsureIsoGuestSSH(ctx, ssh, in.VM, SSHRemoteRunner, console, keySource, in.StateDir); err != nil {
				return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: bootstrap-ssh: %w", err)
			} else if note != "" {
				fmt.Fprintf(os.Stderr, "%s\n", note)
				notes = append(notes, note)
			}
		}
		fmt.Fprintf(os.Stderr, "Waiting for sshd on %s...\n", in.Alias)
		if err := kit.WaitForSSH(ctx, ssh, poll("ssh-ready")); err != nil {
			return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: wait-for-sshd: %w", err)
		}
		if in.VM.Source.Kind == "cloud_image" || in.VM.CloudInit != nil {
			if err := kit.WaitForCloudInit(ctx, ssh, poll("cloud-init")); err != nil {
				return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: wait-for-cloud-init: %w", err)
			}
			if err := kit.WaitForPackageLock(ctx, ssh, poll("pkg-lock")); err != nil {
				return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: wait-for-package-lock: %w", err)
			}
		}

		// An ISO-installed guest does not meet charly's passwordless-sudo deploy precondition:
		// the distro's own installer created the account, and neither archinstall's answer file
		// nor Omarchy's orchestrator can grant NOPASSWD. Establish it once, before anything
		// that needs root — EnsureCharlyInGuest below is the first such thing. No-op for every
		// other source kind, and idempotent on re-deploys.
		if note, err := EnsureIsoGuestSudo(ctx, ssh, in.VM, SSHRemoteRunner); err != nil {
			return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: %w", err)
		} else if note != "" {
			fmt.Fprintf(os.Stderr, "%s\n", note)
			notes = append(notes, note)
		}

		// (d) ensure charly is in the guest (host-surface scp against the alias).
		msg, err := kit.EnsureCharlyInGuest(ctx, ssh, host.CharlyBin, host.Version, charlyInstallStrategy(in.VM))
		if err != nil {
			return nil, fmt.Errorf("plugin-deploy-vm prepare-venue: ensure charly in guest: %w", err)
		}
		notes = append(notes, msg)
	}

	// (e) NO State patch shipped here (RCA #6, FINAL/K5 unit 6a — hard cutover, was: "the
	// VmDeployState patch... the plugin can't touch charly.yml... Carry the prior instance-id/
	// disk/seed forward"). That WAS a SECOND, independent writer of vm_state — this reply's State
	// used to round-trip through substrate_lifecycle_grpc.go's generic PrepareVenue persist
	// (deploykit.SaveDeployState), keyed by spec.ParseDeployKey(name) — the RAW, UNSANITIZED
	// deploy name — never the canonical "vm:"+VmDomainIdentity(name) key
	// candy/plugin-vm/vm_create_orchestrate.go's hostConfigPersist already writes authoritatively.
	// For a NESTED deploy (a dotted name), that second write poisoned the per-host overlay: every
	// SUBSEQUENT load hit ValidateDeploymentName's dot-rejection (sdk/spec/deploy_tree_validate.go). The
	// InstanceID/DiskPath/SeedIso carry-forward this used to do is now genuinely unnecessary — the
	// canonical entry already holds them stably (populated by `charly vm create`'s own disk-build
	// flow) and is never touched by anything else, so there is nothing to "carry forward" through
	// a second writer. ONE writer, ONE key: the substrate (candy/plugin-vm, via
	// vm_create_orchestrate.go) owns its own persistence end to end.
	return marshalReply(spec.PrepareVenueReply{
		Venue: spec.VenueDescriptor{Kind: "ssh", Host: in.Alias, ConnectTimeout: 10},
		Notes: notes,
	})
}

// charlyInstallStrategy extracts spec.cloud_init.charly_install.strategy ("" → auto).
func charlyInstallStrategy(vm *spec.ResolvedVm) string {
	if vm != nil && vm.CloudInit != nil && vm.CloudInit.CharlyInstall != nil {
		return vm.CloudInit.CharlyInstall.Strategy
	}
	return ""
}

// vmPostApply deploys each nested target:pod child as a PERSISTENT in-guest quadlet (the three-seam
// interleave: host `box build` + `vm cp-box` via the cli seam; guest `from-box` over the LIVE guest
// executor). exec is the guest executor the proxy serves for PostApply.
func vmPostApply(ctx context.Context, exec *sdk.Executor, p lifecycleParams, host spec.HostEnv) (*pb.InvokeReply, error) {
	var node spec.Deploy
	if err := json.Unmarshal(p.Node, &node); err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm post-apply: decode node: %w", err)
	}
	if !node.HasMembers() {
		return marshalReply(struct{}{})
	}
	// `vm cp-box` reaches the guest over the managed ssh alias (charly-<domain>), so it addresses the
	// running VM by its DOMAIN IDENTITY, not the entity.
	domain := domainIdentity(p)

	// Deliver the HOST's own charly to a /tmp path OUTSIDE $PATH (the from-box authority — never the
	// guest's possibly-stale PATH charly), invoked by explicit path. One delivery for every child.
	charlyCmd := "/tmp/charly-" + host.Version
	content, err := os.ReadFile(host.CharlyBin)
	if err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm post-apply: read host charly %s: %w", host.CharlyBin, err)
	}
	if err := exec.PutFile(ctx, charlyCmd, content, 0o755, false); err != nil {
		return nil, fmt.Errorf("plugin-deploy-vm post-apply: deliver host charly into guest: %w", err)
	}

	for _, child := range inGuestPodMembers(&node) {
		asRef := "localhost/charly-" + child.Name + ":latest"
		fmt.Fprintf(os.Stderr, "Deploying nested pod %s.%s (%s) as a persistent in-guest quadlet...\n", domain, child.Name, child.Node.Image)
		if _, err := vmCli(ctx, exec, false, false, "box", "build", child.Node.Image); err != nil {
			return nil, fmt.Errorf("build nested image %s (%s): %w", child.Name, child.Node.Image, err)
		}
		if _, err := vmCli(ctx, exec, false, false, "vm", "cp-box", domain, child.Node.Image, "--as", asRef, "--rootless"); err != nil {
			return nil, fmt.Errorf("cp-box nested %s -> guest: %w", child.Name, err)
		}
		script := fmt.Sprintf(
			"sudo loginctl enable-linger \"$(id -un)\" >/dev/null 2>&1 || true\n"+
				"export XDG_RUNTIME_DIR=\"/run/user/$(id -u)\"\n"+
				"%s deploy from-box %s %s",
			charlyCmd, asRef, child.Name)
		if err := exec.RunUser(ctx, script, nil); err != nil {
			return nil, fmt.Errorf("deploy nested pod %s in guest: %w", child.Name, err)
		}
		fmt.Fprintf(os.Stderr, "Nested pod %s.%s deployed (persistent in-guest quadlet)\n", domain, child.Name)
	}
	return marshalReply(struct{}{})
}

// inGuestPodMembers filters the node's IN-SUBSTRATE members down to the nested
// target:pod children vmPostApply deploys as persistent in-guest quadlets. The
// member-tree successor of the former Children-map walk (spec 2106): the former
// Children map IS the in-substrate POSITION of the one ordered Member list —
// deploy-level members ride the shared network host-side, never in the venue.
func inGuestPodMembers(node *spec.Deploy) []*spec.Member {
	var out []*spec.Member
	for _, m := range node.InSubstrateMembers() {
		if m.Node == nil || m.Node.Image == "" {
			continue
		}
		switch m.Node.Target {
		case "", "pod", "container":
		default:
			continue // android / kubernetes / vm members are not in-guest pods
		}
		out = append(out, m)
	}
	return out
}

// vmStatus reads `charly vm list` and walks for this VM's domain row (want = "charly-<domain>", the
// per-deploy domain identity — NOT the shared entity).
func vmStatus(ctx context.Context, exec *sdk.Executor, domain string) (*pb.InvokeReply, error) {
	r, err := vmCli(ctx, exec, true, true, "vm", "list")
	if err != nil {
		return marshalReply(map[string]any{"State": "unknown"})
	}
	want := "charly-" + domain
	for _, line := range strings.Split(r.Stdout, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != want {
			continue
		}
		state := fields[len(fields)-1]
		return marshalReply(map[string]any{
			"State":   state,
			"Healthy": state == "running",
			"Details": map[string]string{"backend": fields[1], "domain": fields[0]},
		})
	}
	return marshalReply(map[string]any{"State": "stopped", "Healthy": false})
}

// vmRebuild destroys + (optionally) rebuilds + recreates + starts the VM, THEN re-applies the deploy's
// candies (+ nested pods) via `charly deploy add <name>` — the path `charly update <vm-bed>` routes
// through (the disposable bed's fresh-rebuild R10 gate). Each leg is a cli-seam `charly` subcommand.
func vmRebuild(ctx context.Context, exec *sdk.Executor, p lifecycleParams) (*pb.InvokeReply, error) {
	ropts, err := decodeRebuildOpts(p.Opts)
	if err != nil {
		return nil, err
	}
	entity := vmEntity(p)       // disk/spec SOURCE (the `vm build` arg + the create's entity positional)
	domain := domainIdentity(p) // per-deploy DOMAIN IDENTITY (destroy/create/start THIS domain)
	if ropts.DryRun {
		return marshalReply(struct{}{})
	}
	_, _ = vmCli(ctx, exec, false, true, "vm", "destroy", entity, "--domain", domain, "--if-exists")
	if ropts.RebuildImage {
		if _, err := vmCli(ctx, exec, false, false, "vm", "build", entity); err != nil {
			return nil, err
		}
	}
	if _, err := vmCli(ctx, exec, false, false, "vm", "create", entity, "--domain", domain); err != nil {
		return nil, err
	}
	// `vm create` already starts the domain; this is the ensure-running guard for a
	// backend that left it defined-but-off. `vm start` is idempotent (an already-running
	// domain is a clean success), so its error is real and must not be discarded.
	if _, err := vmCli(ctx, exec, false, false, "vm", "start", entity, "--domain", domain); err != nil {
		return nil, err
	}
	if _, err := vmCli(ctx, exec, false, false, rebuildDeployAddArgs(p.Name, ropts)...); err != nil {
		return nil, err
	}
	return marshalReply(struct{}{})
}

// decodeRebuildOpts reads the rebuild options the host sends — spec.DeployTargetRebuildOpts in
// its wire form (`rebuild_image`, `dry_run`, `dev_local_pkg`, `tag`).
func decodeRebuildOpts(raw []byte) (spec.DeployTargetRebuildOpts, error) {
	var ropts spec.DeployTargetRebuildOpts
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &ropts); err != nil {
			return ropts, fmt.Errorf("plugin-deploy-vm rebuild: decode opts: %w", err)
		}
	}
	return ropts, nil
}

// rebuildDeployAddArgs re-applies the deployment after the domain is recreated; a check bed's
// rebuild re-applies it as the bed's own deploy, so it installs the build under test again.
func rebuildDeployAddArgs(name string, ropts spec.DeployTargetRebuildOpts) []string {
	args := []string{"deploy", "add", name}
	if ropts.DevLocalPkg {
		args = append(args, "--dev-local-pkg")
	}
	return args
}

// vmPostTeardown removes the managed ssh-config stanza (host file I/O the co-located plugin does),
// stripping the Include line when it was the last managed alias, runs the vm ephemeral-lifecycle
// teardown (dispatchVmEphemeralTeardown — F6 vm-lifecycle move, coneB-vmlifecycle), and ships the
// charly.yml deploy-entry keys for the host to remove (the plugin cannot touch charly.yml itself).
// Everything keys off the per-deploy DOMAIN IDENTITY so a teardown removes ONLY this deploy's
// artifacts — never a sibling bed's (the collision this cutover eliminates).
func vmPostTeardown(ctx context.Context, exec *sdk.Executor, p lifecycleParams, host spec.HostEnv) (*pb.InvokeReply, error) {
	domain := domainIdentity(p)

	// Ephemeral-lifecycle teardown FIRST (mirrors the pre-move host hook's ordering — it ran
	// BEFORE the substrate's own OpPostTeardown body).
	if err := dispatchVmEphemeralTeardown(ctx, exec, p, domain); err != nil {
		return nil, err
	}

	// Destroy the libvirt/qemu DOMAIN — `deploy del`'s ONLY domain-teardown owner. The Del path
	// replays the in-guest ReverseOps and removes host config, but nothing else tore down the venue,
	// so a non-ephemeral vm deploy leaked a running domain (#69b). Keyed by the per-deploy DOMAIN
	// IDENTITY (--domain) so it removes ONLY this deploy's domain, never a sibling bed's; --keep-deploy
	// leaves the charly.yml entry cleanup to the RemoveEntries below (single owner). Best-effort: a
	// deploy whose domain is already stopped/gone must not fail the whole teardown (`vm destroy`
	// hard-errors on an absent domain, and bestEffort swallows it).
	_, _ = vmCli(ctx, exec, false, true, "vm", "destroy", vmEntity(p), "--domain", domain, "--keep-deploy", "--if-exists")

	if remaining, err := kit.RemoveVmSshStanza(host.Home, kit.VmSshAlias(domain)); err != nil {
		fmt.Fprintf(os.Stderr, "note: ssh-config stanza cleanup: %v\n", err)
	} else if remaining == 0 {
		if err := kit.RemoveSshConfigInclude(host.Home); err != nil {
			fmt.Fprintf(os.Stderr, "note: ssh-config include cleanup: %v\n", err)
		}
	}

	// Two entries carry this deploy's state, both keyed by the deploy IDENTITY (never the shared
	// entity, and never a `vm:`-prefixed key since the #301 identity cutover):
	//   - the deploy-state entry the proxy persisted under the deploy name (p.Name), and
	//   - the port/instance-id entry runVmSpecCreate persisted under the domain identity.
	// Removing them by identity (not vm:<entity>) avoids deploykit.RemoveVmDeployEntry's From-scan
	// over-matching sibling beds that share the entity.
	return marshalReply(spec.PostTeardownReply{RemoveEntries: vmTeardownRemoveEntries(p.Name, domain)})
}

// vmTeardownRemoveEntries returns the per-host deploy-entry keys a vm teardown removes: the
// deploy name (p.Name) and the per-deploy DOMAIN IDENTITY. Both are IDENTITY keys — the `vm:`
// addressing prefix is NOT part of the per-host key since the #301 identity cutover, so a
// teardown that named `vm:<domain>` would leave the identity-keyed entry behind (entries
// accumulate). Extracted from vmPostTeardown so the key set is unit-testable without a live
// executor.
func vmTeardownRemoveEntries(name, domain string) []string {
	entries := []string{name}
	if domain != name {
		entries = append(entries, domain)
	}
	return entries
}

// cliOK returns an empty-struct reply, propagating a cli error.
func cliOK(_ spec.CliReply, err error) (*pb.InvokeReply, error) {
	if err != nil {
		return nil, err
	}
	return marshalReply(struct{}{})
}

// marshalReply marshals v into a *pb.InvokeReply.ResultJson.
func marshalReply(v any) (*pb.InvokeReply, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &pb.InvokeReply{ResultJson: b}, nil
}

// shouldPublishStanza answers whether prepare-venue may write the managed ssh-config stanza.
//
// It is a named function rather than an inline `&&` because the condition it replaced was wrong
// in a way that was invisible at the call site: it read as "skip when auto-boot will write it"
// but actually meant "skip when no port is persisted yet", and those diverge on every rebuild.
//
// The rule: `vm create` is the AUTHORITY on the stanza. prepare-venue writes it only when
// `vm create` is not going to — never after it — and only for a KNOWN port: the deployment's
// recorded `ssh` publication (D-PUB-3). A dry run with no record knows no port, and a stanza
// with `Port 0` would point `ssh <alias>` at nothing.
func shouldPublishStanza(sshPort int, deferToAutoBoot, createdByAutoBoot bool) bool {
	return sshPort > 0 && !deferToAutoBoot && !createdByAutoBoot
}

// knownHostsPathFor decides which known_hosts file this VM's managed ssh alias records into.
//
// An installer-ISO guest must record NONE. It changes its SSH host identity exactly once: the
// live installer environment brings up its own sshd with freshly generated host keys, the first
// thing to connect pins that key under `accept-new`, and then the installer finishes and the
// guest reboots into the INSTALLED system whose host keys are entirely different. Every
// connection after that fails with "Host key verification failed", polling cannot recover, and
// the readiness gate below burns its whole cap.
//
// Whether the doomed key is pinned at all is a RACE against the install finishing, which is why
// this presents as intermittent rather than as a clean failure.
//
// /dev/null rather than a relaxed StrictHostKeyChecking: `accept-new` still applies, so the
// first connection is accepted exactly as before and nothing is ever RECORDED to conflict with.
// What is given up is host-key continuity for a per-domain loopback guest whose login key charly
// generated itself — against a guest that is otherwise unusable.
//
// DUPLICATION, ACKNOWLEDGED: plugin-vm's publishVmSshAlias applies the same rule, because both
// are writers of the same stanza. The single-owner version (a shared kit.VmKnownHostsFile) was
// implemented and BLOCKED as a partial cutover — a shared function lands with zero callers, and
// the consumers can only adopt it after it is tagged, so no single PR can both add it and use
// it. Rather than leave the bug open behind a three-repo chain, the rule is expressed here too,
// and TestKnownHostsPathFor names the other location so the pair is findable from either side.
func knownHostsPathFor(sourceKind, stateDir string) string {
	if sourceKind == "iso" {
		return os.DevNull
	}
	return filepath.Join(stateDir, "known_hosts")
}
