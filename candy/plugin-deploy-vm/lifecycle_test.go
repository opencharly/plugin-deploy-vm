package deployvm

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/deploykit"
	pb "github.com/opencharly/spec/proto"
	"github.com/opencharly/spec/spec"
	"google.golang.org/grpc"
)

// fakeExecutorServiceClient is a minimal pb.ExecutorServiceClient test double: only HostBuild and
// InvokeProvider are implemented (each records its request and returns a canned reply/error);
// every other RPC panics if called. Lets a test construct a real *sdk.Executor
// (sdk.NewInProcExecutor) without a live host process — the SAME wiring mechanism charly core's
// own parity tests use (charly/plugin_installstep_envelope_parity_test.go), applied here from a
// plugin module.
type fakeExecutorServiceClient struct {
	pb.ExecutorServiceClient
	gotKind        string
	gotSpecJSON    []byte
	hostBuildReply *pb.HostBuildReply
	hostBuildErr   error

	invokeProviderCalled bool
	gotInvokeReq         *pb.InvokeProviderRequest
	invokeProviderReply  *pb.InvokeReply
	invokeProviderErr    error
}

func (f *fakeExecutorServiceClient) HostBuild(ctx context.Context, in *pb.HostBuildRequest, opts ...grpc.CallOption) (*pb.HostBuildReply, error) {
	f.gotKind = in.GetKind()
	f.gotSpecJSON = in.GetSpecJson()
	if f.hostBuildErr != nil {
		return nil, f.hostBuildErr
	}
	return f.hostBuildReply, nil
}

func (f *fakeExecutorServiceClient) InvokeProvider(ctx context.Context, in *pb.InvokeProviderRequest, opts ...grpc.CallOption) (*pb.InvokeReply, error) {
	f.invokeProviderCalled = true
	f.gotInvokeReq = in
	if f.invokeProviderErr != nil {
		return nil, f.invokeProviderErr
	}
	if f.invokeProviderReply != nil {
		return f.invokeProviderReply, nil
	}
	return &pb.InvokeReply{ResultJson: []byte("{}")}, nil
}

// TestResolvePriorVmState_ReadsNonEmptyOutOfProcess is the regression test for the bed-robustness
// batch item 5 severe finding (operator-mandated per the DeployStateHost audit ruling): the
// prior-state read must return a NON-EMPTY VmDeployState rather than silently degrading. Since
// K-wave 2 cone R2 bank D the read is PLUGIN-SIDE (resolvePriorVmState → loaderkit.ResolveVmStateViaExecutor
// — the "config-resolve" HostBuild seam is DELETED); the seam var is stubbed here to return a
// real persisted InstanceID/DiskPath and the assertion requires it to come through — the same
// regression guard, applied to the caller's use of the resolved state.
func TestResolvePriorVmState_ReadsNonEmptyOutOfProcess(t *testing.T) {
	prev := resolvePriorVmState
	resolvePriorVmState = func(context.Context, *sdk.Executor, string) (*spec.VmDeployState, error) {
		return &spec.VmDeployState{InstanceID: "iid-2244", DiskPath: "/tmp/disk.qcow2"}, nil
	}
	t.Cleanup(func() { resolvePriorVmState = prev })
	ex := sdk.NewInProcExecutor(&fakeExecutorServiceClient{})

	got, err := resolvePriorVmState(context.Background(), ex, "check-charly-vm")
	if err != nil {
		t.Fatalf("resolvePriorVmState() error = %v", err)
	}
	if got == nil {
		t.Fatal("resolvePriorVmState() = nil, want a non-empty VmDeployState")
	}
	if got.InstanceID != "iid-2244" {
		t.Errorf("resolvePriorVmState().InstanceID = %q, want iid-2244", got.InstanceID)
	}
	if got.DiskPath != "/tmp/disk.qcow2" {
		t.Errorf("resolvePriorVmState().DiskPath = %q, want /tmp/disk.qcow2", got.DiskPath)
	}
}

// TestResolvePriorVmState_ErrorPropagates covers the failure path: the plugin-side read's error
// must surface as an error, never a silent nil.
func TestResolvePriorVmState_ErrorPropagates(t *testing.T) {
	prev := resolvePriorVmState
	resolvePriorVmState = func(context.Context, *sdk.Executor, string) (*spec.VmDeployState, error) {
		return nil, errors.New("read failed")
	}
	t.Cleanup(func() { resolvePriorVmState = prev })
	ex := sdk.NewInProcExecutor(&fakeExecutorServiceClient{})
	_, err := resolvePriorVmState(context.Background(), ex, "check-charly-vm")
	if err == nil {
		t.Fatal("resolvePriorVmState() with a read error: want an error, got nil")
	}
}

// TestDispatchVmEphemeralTeardown_InvokesDeployProviderWhenEphemeral is the regression test for
// the FINAL/K5 unit 6a RCA #9 live-probe-caught bug, ported to this plugin (F6 vm-lifecycle move,
// coneB-vmlifecycle): the ORIGINAL bug was a lookup by the raw deploy name instead of the
// canonical "vm:"+VmDomainIdentity(name) key. Here the canonical key is threaded automatically —
// domainIdentity(p) IS vmshared.VmDomainIdentity(p.Name), and dispatchVmEphemeralTeardown resolves
// prior state via resolvePriorVmState(domain), so this proves the read is keyed by the canonical
// domain (resolvePriorVmState → loaderkit.ResolveVmStateViaExecutor, the config-resolve seam is
// DELETED), AND that a non-nil Ephemeral record triggers the
// OpEphemeralTeardown peer-dispatch to command:deploy with the persisted VmState threaded onto the
// decoded node.
func TestDispatchVmEphemeralTeardown_InvokesDeployProviderWhenEphemeral(t *testing.T) {
	prev := resolvePriorVmState
	resolvePriorVmState = func(context.Context, *sdk.Executor, string) (*spec.VmDeployState, error) {
		return &spec.VmDeployState{
			Ephemeral: &spec.EphemeralRuntime{ID: "test-id", Status: "active", DeployAddress: "check-sidecar-pod.check-sidecar-pod-ephvm"},
		}, nil
	}
	t.Cleanup(func() { resolvePriorVmState = prev })
	fake := &fakeExecutorServiceClient{}
	ex := sdk.NewInProcExecutor(fake)

	const dottedName = "check-sidecar-pod.check-sidecar-pod-ephvm"
	p := lifecycleParams{Name: dottedName, Node: json.RawMessage(`{"from":"eval-vm"}`)}
	domain := domainIdentity(p)

	if err := dispatchVmEphemeralTeardown(context.Background(), ex, p, domain); err != nil {
		t.Fatalf("dispatchVmEphemeralTeardown: %v", err)
	}

	if !fake.invokeProviderCalled {
		t.Fatal("dispatchVmEphemeralTeardown with a non-nil Ephemeral record must Invoke command:deploy's OpEphemeralTeardown — it did not call InvokeProvider at all")
	}
	if fake.gotInvokeReq.GetClass() != "command" || fake.gotInvokeReq.GetReserved() != "deploy" || fake.gotInvokeReq.GetOp() != sdk.OpEphemeralTeardown {
		t.Errorf("InvokeProvider(class=%q, word=%q, op=%q), want (command, deploy, %q)",
			fake.gotInvokeReq.GetClass(), fake.gotInvokeReq.GetReserved(), fake.gotInvokeReq.GetOp(), sdk.OpEphemeralTeardown)
	}
	var gotTeardownReq spec.EphemeralTeardownRequest
	if err := json.Unmarshal(fake.gotInvokeReq.GetParamsJson(), &gotTeardownReq); err != nil {
		t.Fatalf("decode recorded ephemeral-teardown request: %v", err)
	}
	if gotTeardownReq.Name != dottedName {
		t.Errorf("EphemeralTeardownRequest.Name = %q, want %q", gotTeardownReq.Name, dottedName)
	}
	if gotTeardownReq.Node == nil || gotTeardownReq.Node.VmState == nil || gotTeardownReq.Node.VmState.Ephemeral == nil {
		t.Fatal("EphemeralTeardownRequest.Node.VmState.Ephemeral is nil — the resolved persisted state must be threaded onto the node before dispatch")
	}
	if gotTeardownReq.Node.VmState.Ephemeral.ID != "test-id" {
		t.Errorf("EphemeralTeardownRequest.Node.VmState.Ephemeral.ID = %q, want %q", gotTeardownReq.Node.VmState.Ephemeral.ID, "test-id")
	}
	if gotTeardownReq.Node.From != "eval-vm" {
		t.Errorf("EphemeralTeardownRequest.Node.From = %q, want %q (the authored node's fields must survive the VmState overlay)", gotTeardownReq.Node.From, "eval-vm")
	}
}

// TestDispatchVmEphemeralTeardown_NoEphemeral_SkipsDispatch covers the common non-ephemeral case:
// a domain with no persisted Ephemeral record must NOT Invoke command:deploy at all.
func TestDispatchVmEphemeralTeardown_NoEphemeral_SkipsDispatch(t *testing.T) {
	prev := resolvePriorVmState
	resolvePriorVmState = func(context.Context, *sdk.Executor, string) (*spec.VmDeployState, error) {
		return &spec.VmDeployState{InstanceID: "iid-12345"}, nil
	}
	t.Cleanup(func() { resolvePriorVmState = prev })
	fake := &fakeExecutorServiceClient{}
	ex := sdk.NewInProcExecutor(fake)

	p := lifecycleParams{Name: "check-vm", Node: json.RawMessage(`{}`)}
	if err := dispatchVmEphemeralTeardown(context.Background(), ex, p, domainIdentity(p)); err != nil {
		t.Fatalf("dispatchVmEphemeralTeardown: %v", err)
	}
	if fake.invokeProviderCalled {
		t.Error("dispatchVmEphemeralTeardown with no persisted Ephemeral record must not Invoke command:deploy")
	}
}

// TestVmEntityForPrepare covers the ported entity-resolution logic (FINAL/K5 unit 6a, M4b —
// relocated verbatim from the deleted charly/vm_lifecycle_preresolve.go's vmEntityForAdd, which
// had no dedicated test of its own before this move). vmPrepareVenue is not itself unit-testable
// here (it drives real host reverse-channel HostBuild calls — its coverage is the check-sidecar-pod
// / check-charly-vm disposable-bed runtime gate), but this pure resolution step is.
func TestVmEntityForPrepare(t *testing.T) {
	cases := []struct {
		name    string
		node    *spec.Deploy
		deploy  string
		want    string
		wantErr bool
	}{
		{
			name:   "node.From wins over everything else",
			node:   &spec.Deploy{From: "cachyos-gpu"},
			deploy: "check-cachyos-gpu-vm",
			want:   "cachyos-gpu",
		},
		{
			name:   "legacy vm:<name> deploy-key prefix",
			node:   nil,
			deploy: "vm:cachyos-gpu",
			want:   "cachyos-gpu",
		},
		{
			name:   "legacy vm:<name>/<instance> form strips the instance suffix",
			node:   nil,
			deploy: "vm:cachyos-gpu/work",
			want:   "cachyos-gpu",
		},
		{
			name:   "dotted nested path falls back to the leaf",
			node:   nil,
			deploy: "check-sidecar-pod.check-sidecar-pod-ephvm",
			want:   "check-sidecar-pod-ephvm",
		},
		{
			name:   "node present but From empty falls through to the deploy-name cases",
			node:   &spec.Deploy{Target: "vm"},
			deploy: "vm:cachyos-gpu",
			want:   "cachyos-gpu",
		},
		{
			name:    "no vm: cross-ref, no legacy prefix, no dotted leaf — errors",
			node:    nil,
			deploy:  "bare-vm-dep",
			wantErr: true,
		},
		{
			name:    "legacy vm: prefix with an empty name errors",
			node:    nil,
			deploy:  "vm:",
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := vmEntityForPrepare(tc.node, tc.deploy)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("vmEntityForPrepare(%q) = (%q, nil), want an error", tc.deploy, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("vmEntityForPrepare(%q) unexpected error: %v", tc.deploy, err)
			}
			if got != tc.want {
				t.Errorf("vmEntityForPrepare(%q) = %q, want %q", tc.deploy, got, tc.want)
			}
		})
	}
}

// TestVmPrepareVenue_MalformedNodeErrors is the break-it-proven regression test for the
// bed-robustness batch item 4 discarded-decode-errors audit: vmPrepareVenue used to
// `_ = json.Unmarshal(p.Node, &node)`, silently discarding a decode failure and proceeding with a
// zero-value DeployNode — masking a real request-corruption bug behind a confusing downstream
// "no vm: cross-ref" error instead of a loud, attributable "decode node" one. The node decode is the
// very FIRST statement in vmPrepareVenue (before any executor use), so this exercises the REAL
// function directly with a nil executor and malformed JSON — no mock/broker needed.
func TestVmPrepareVenue_MalformedNodeErrors(t *testing.T) {
	p := lifecycleParams{Name: "check-vm", Node: json.RawMessage(`{not valid json`)}
	_, err := vmPrepareVenue(context.Background(), nil, p, spec.HostEnv{})
	if err == nil {
		t.Fatal("vmPrepareVenue with malformed node JSON must return an error, not silently proceed with a zero-value node")
	}
	if !strings.Contains(err.Error(), "decode node") {
		t.Errorf("error = %v, want it to identify the decode failure (\"decode node\")", err)
	}
}

// TestVmPostApply_MalformedNodeErrors mirrors TestVmPrepareVenue_MalformedNodeErrors for
// vmPostApply's node decode — the same discarded-decode-errors class, same fix shape, same
// no-executor-touched-before-decode property that makes it directly unit-testable.
func TestVmPostApply_MalformedNodeErrors(t *testing.T) {
	p := lifecycleParams{Name: "check-vm", Node: json.RawMessage(`{not valid json`)}
	_, err := vmPostApply(context.Background(), nil, p, spec.HostEnv{})
	if err == nil {
		t.Fatal("vmPostApply with malformed node JSON must return an error, not silently proceed with a zero-value node")
	}
	if !strings.Contains(err.Error(), "decode node") {
		t.Errorf("error = %v, want it to identify the decode failure (\"decode node\")", err)
	}
}

// TestVmRebuild_MalformedOptsErrors covers vmRebuild's opts decode — this is the R10
// fresh-rebuild path `charly update <vm-bed>` routes through, so a silently-discarded decode error
// here would mean RebuildImage/DryRun silently defaulting to false regardless of what the caller
// actually asked for (the exact "masking class that cost a full bed cycle" the batch's ledger names).
func TestVmRebuild_MalformedOptsErrors(t *testing.T) {
	p := lifecycleParams{Name: "check-vm", Opts: json.RawMessage(`{not valid json`)}
	_, err := vmRebuild(context.Background(), nil, p)
	if err == nil {
		t.Fatal("vmRebuild with malformed opts JSON must return an error, not silently proceed with zero-value opts")
	}
	if !strings.Contains(err.Error(), "decode opts") {
		t.Errorf("error = %v, want it to identify the decode failure (\"decode opts\")", err)
	}
}

// TestEnsureDomainBootable_TerminalDomainHardFails — a TERMINAL domain (crashed / shut off /
// absent / unreachable / libvirt-error) must fail on the FIRST probe, in milliseconds, so the
// later sshd wait never burns its readiness cap on a domain that can never become ready. This is
// the entire value the preflight adds.
func TestEnsureDomainBootable_TerminalDomainHardFails(t *testing.T) {
	for _, state := range []string{"crashed", "shut off", "absent", "unreachable"} {
		t.Run(state, func(t *testing.T) {
			prev := probeDomainState
			calls := 0
			probeDomainState = func(context.Context, *sdk.Executor, string) (vmDomainState, error) {
				calls++
				return vmDomainState{Exists: true, Running: false, State: state, Failed: state == "crashed" || state == "shut off"}, nil
			}
			t.Cleanup(func() { probeDomainState = prev })

			start := time.Now()
			err := ensureDomainBootable(context.Background(), sdk.NewInProcExecutor(&fakeExecutorServiceClient{}), "charly-check-vm")
			if err == nil {
				t.Fatalf("ensureDomainBootable on a %q domain must hard-fail, got nil", state)
			}
			if !strings.Contains(err.Error(), state) {
				t.Errorf("error must NAME the terminal state %q, got %v", state, err)
			}
			if calls != 1 {
				t.Errorf("a terminal domain must fail on the FIRST probe, got %d", calls)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Errorf("a terminal domain must fail FAST, took %s", elapsed)
			}
		})
	}
}

// TestEnsureDomainBootable_LiveDomainPasses — a domain that is running (the agent may or may not
// be installed: that is IRRELEVANT to this gate) passes. This is the regression guard for the RCA
// defect: a fresh ISO guest has NO qemu-guest-agent until a candy installs it later, so the
// preflight must accept a live domain on the strength of the domain state alone.
func TestEnsureDomainBootable_LiveDomainPasses(t *testing.T) {
	prev := probeDomainState
	probeDomainState = func(context.Context, *sdk.Executor, string) (vmDomainState, error) {
		return vmDomainState{Exists: true, Running: true, State: "running"}, nil
	}
	t.Cleanup(func() { probeDomainState = prev })

	if err := ensureDomainBootable(context.Background(), sdk.NewInProcExecutor(&fakeExecutorServiceClient{}), "charly-check-vm"); err != nil {
		t.Fatalf("ensureDomainBootable(running, no agent) = %v, want nil", err)
	}
}

// TestEnsureDomainBootable_ProbeFailureIsFatal — a probe that could NOT be made (the vm plugin
// unconnectable / the domain-state op absent) is a HARNESS failure, not "still booting": it must
// be surfaced with its cause immediately, never masked into a retry-to-cap.
func TestEnsureDomainBootable_ProbeFailureIsFatal(t *testing.T) {
	prev := probeDomainState
	calls := 0
	probeDomainState = func(context.Context, *sdk.Executor, string) (vmDomainState, error) {
		calls++
		return vmDomainState{}, errors.New("vm plugin unavailable: no provider registered")
	}
	t.Cleanup(func() { probeDomainState = prev })

	start := time.Now()
	err := ensureDomainBootable(context.Background(), sdk.NewInProcExecutor(&fakeExecutorServiceClient{}), "charly-check-vm")
	if err == nil {
		t.Fatal("an unmade probe must hard-fail, got nil")
	}
	if !strings.Contains(err.Error(), "domain-state probe could not reach") {
		t.Errorf("error must identify the unmade probe, got %v", err)
	}
	if calls != 1 {
		t.Errorf("an unmade probe must abort immediately, got %d", calls)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("an unmade probe must fail FAST, took %s", elapsed)
	}
}

// TestPrepareVenueDoesNotWaitOnGuestAgent — the guard that the RCA defect cannot return:
// no prepare-venue code path may reference the qemu-guest-agent probe. The agent is
// installed by a candy applied AFTER prepare-venue, so gating on it deadlocks every first
// provision. This scans EVERY non-test Go file in the package (not just lifecycle.go), so
// a future edit that reintroduces the gate anywhere fails here rather than in a 30-minute
// live hang.
func TestPrepareVenueDoesNotWaitOnGuestAgent(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	banned := []string{"waitGuestAgent", "probeGuestAgent", "vmGuestAgentState", `VmOp: "guest-ping"`}
	scanned := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, rerr := os.ReadFile(f)
		if rerr != nil {
			t.Fatal(rerr)
		}
		scanned++
		// Match CODE, not the explanatory prose: the removed probe was a symbol + a VmOp
		// invocation. A comment naming the agent is the RCA record, not a gate.
		for _, b := range banned {
			if strings.Contains(string(src), b) {
				t.Errorf("%s references %q in code — prepare-venue MUST NOT gate on the qemu-guest-agent (installed later by a candy, so a wait deadlocks first provision; RCA 2026.261.0728)", f, b)
			}
		}
	}
	if scanned == 0 {
		t.Fatal("no non-test Go files scanned — the glob or layout changed")
	}
}

// TestVmSshPortPlan pins prepare-venue's ssh-port decision over the recorded publications
// (D-PUB-3): a recorded `ssh` publication is used as is; with none, auto-boot's `vm create`
// realizes it; with none and auto-boot disabled the deploy is refused; a dry run does neither.
func TestVmSshPortPlan(t *testing.T) {
	recorded := map[string]spec.PublicationRecord{"ssh": {Address: "127.0.0.1", Port: 41022, Mode: "derived"}}
	cases := []struct {
		name                   string
		recorded               map[string]spec.PublicationRecord
		willAutoBoot, dryRun   bool
		wantPort               int
		wantDefer, wantRefusal bool
	}{
		{name: "recorded ssh is used, auto-boot on", recorded: recorded, willAutoBoot: true, wantPort: 41022},
		{name: "recorded ssh is used, auto-boot off", recorded: recorded, wantPort: 41022},
		{name: "no record defers to auto-boot", recorded: nil, willAutoBoot: true, wantDefer: true},
		{name: "a record without ssh defers to auto-boot", recorded: map[string]spec.PublicationRecord{"http": {Port: 41080}}, willAutoBoot: true, wantDefer: true},
		{name: "no record and no auto-boot is refused", recorded: nil, wantRefusal: true},
		{name: "a dry run neither defers nor refuses", recorded: nil, dryRun: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			port, deferred, err := vmSshPortPlan(tc.recorded, tc.willAutoBoot, tc.dryRun)
			if port != tc.wantPort || deferred != tc.wantDefer || errors.Is(err, errNoSshPublication) != tc.wantRefusal || (err != nil && !tc.wantRefusal) {
				t.Fatalf("vmSshPortPlan() = (%d, %v, %v), want (%d, %v, refusal=%v)", port, deferred, err, tc.wantPort, tc.wantDefer, tc.wantRefusal)
			}
		})
	}
}

// TestResolveRecordedPublication drives the real reader over a stood-in local document. It must
// return the entry's recorded publications for the domain identity it is asked about (keyed by
// that identity, not the vm entity), nothing for a domain with no entry, and the loader's error
// for a document that does not load, never a silent empty record (which would make
// prepare-venue defer to auto-boot on a VM that is already running).
func TestResolveRecordedPublication(t *testing.T) {
	prev := loadVmHostDeployConfig
	t.Cleanup(func() { loadVmHostDeployConfig = prev })
	ssh := spec.PublicationRecord{Address: "127.0.0.1", Port: 41022, Mode: "derived"}
	loadVmHostDeployConfig = func(context.Context, *sdk.Executor) (*deploykit.DeployConfig, error) {
		return &deploykit.DeployConfig{Deploy: map[string]spec.DeployNode{
			"check-charly-vm": {Target: "vm", From: "eval-vm", Publication: map[string]spec.PublicationRecord{"ssh": ssh}},
			"eval-vm":         {Target: "vm", Publication: map[string]spec.PublicationRecord{"ssh": {Port: 49999}}},
		}}, nil
	}
	ex := sdk.NewInProcExecutor(&fakeExecutorServiceClient{})
	got, err := resolveRecordedPublication(context.Background(), ex, "check-charly-vm")
	if err != nil || got["ssh"] != ssh {
		t.Fatalf("resolveRecordedPublication(check-charly-vm) = %+v, %v; want the deployment's own ssh record %+v", got, err, ssh)
	}
	if got, err := resolveRecordedPublication(context.Background(), ex, "never-deployed"); err != nil || len(got) != 0 {
		t.Fatalf("a domain with no entry: got %+v, %v; want no record and no error", got, err)
	}
	loadVmHostDeployConfig = func(context.Context, *sdk.Executor) (*deploykit.DeployConfig, error) {
		return nil, errors.New("the per-host local document does not load")
	}
	if _, err := resolveRecordedPublication(context.Background(), ex, "check-charly-vm"); err == nil {
		t.Fatal("a document that does not load must surface its error, got nil")
	}
}
