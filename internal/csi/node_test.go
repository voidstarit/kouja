package csi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func fakeCommands(t testing.TB) {
	t.Helper()
	directory := t.TempDir()
	scripts := map[string]string{
		"mountpoint": "#!/bin/sh\nexit ${FAKE_MOUNTPOINT:-1}\n",
		"findmnt":    "#!/bin/sh\ncase \"$*\" in *missing*|*not-mounted*) exit 1;; esac\ncase \"$*\" in *SOURCE,OPTIONS*) echo \"${FAKE_MOUNT_SOURCE:-/dev/null} ${FAKE_MOUNT_OPTIONS:-rw,relatime}\";; *OPTIONS*) echo \"${FAKE_MOUNT_OPTIONS:-rw,relatime}\";; *SOURCE,FSTYPE*) echo '/dev/sda ext4';; *) echo \"${FAKE_FSTYPE:-ext4}\";; esac\n",
		"mount":      "#!/bin/sh\nexit 0\n",
		"umount":     "#!/bin/sh\nexit 0\n",
		"resize2fs":  "#!/bin/sh\nexit 0\n",
		"xfs_growfs": "#!/bin/sh\nexit 0\n",
		"blkid":      "#!/bin/sh\nexit 1\n",
		"mkfs.ext4":  "#!/bin/sh\nexit 0\n",
		"mkfs.xfs":   "#!/bin/sh\nexit 0\n",
		"blockdev":   "#!/bin/sh\nexit 0\n",
		"nvme": `#!/bin/sh
case "$1" in
  list) printf '%s\n' '{"Devices":[{"DevicePath":"/dev/null","SubsystemNQN":"nqn.target"}]}' ;;
  list-subsys) exit 0 ;;
  *) exit 0 ;;
esac
`,
		"iscsiadm": `#!/bin/sh
if [ -n "$FAKE_ISCSI_LOG" ]; then printf '%s\n' "$*" >> "$FAKE_ISCSI_LOG"; fi
if [ "$1" = "-m" ] && [ "$2" = "session" ] && [ "$3" = "-P" ]; then
  printf 'Target: iqn.other (non-flash)\n\tscsi1 Channel 00 Id 0 Lun: 0\n\t\tAttached scsi disk kouja-decoy\t\tState: running\n'
  printf 'Target: iqn.target (non-flash)\n\tscsi2 Channel 00 Id 0 Lun: 0\n\t\tAttached scsi disk null\t\tState: running\n'
  exit 0
fi
if [ "$1" = "-m" ] && [ "$2" = "session" ]; then
  [ -n "$FAKE_ISCSI_SESSION" ] && printf '%s\n' "$FAKE_ISCSI_SESSION"
  exit 0
fi
if [ "$1" = "-m" ] && [ "$2" = "node" ]; then
  case " $* " in
    *" -o show "*) printf 'node.startup = %s\n' "${FAKE_ISCSI_STARTUP:-manual}"; exit 0 ;;
    *" --login "*) exit 0 ;;
  esac
fi
exit 0
`,
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(body), 0o755); err != nil { //nolint:gosec // executable test fixture
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", directory+":"+os.Getenv("PATH"))
}

func bddTestNodeLifecycleAndExpand(t testing.TB) {
	fakeCommands(t)
	node := NewNode("node-1", "nqn.test", "ext4")
	target := filepath.Join(t.TempDir(), "target")
	fakeKey := "NVMeTLSkey-1:01:" + "test:"
	request := &csipb.NodePublishVolumeRequest{
		VolumeId: "vol-1", TargetPath: target,
		PublishContext: map[string]string{
			"protocol": "nvme-tcp", "target": "nqn.target", "portal": "127.0.0.1:4420",
			"nsid": "1", "credential": fakeKey,
		},
		VolumeCapability: &csipb.VolumeCapability{
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{FsType: "ext4"}},
		},
	}
	if _, err := node.NodePublishVolume(context.Background(), request); err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}
	if _, err := node.NodeExpandVolume(context.Background(), &csipb.NodeExpandVolumeRequest{
		VolumeId: "vol-1", VolumePath: target,
	}); err != nil {
		t.Fatalf("NodeExpandVolume: %v", err)
	}
	t.Setenv("FAKE_MOUNTPOINT", "0")
	if _, err := node.NodeUnpublishVolume(context.Background(), &csipb.NodeUnpublishVolumeRequest{
		VolumeId: "vol-1", TargetPath: target,
	}); err != nil {
		t.Fatalf("NodeUnpublishVolume: %v", err)
	}
	if _, err := node.NodeGetVolumeStats(context.Background(), &csipb.NodeGetVolumeStatsRequest{VolumePath: target}); err != nil {
		t.Fatalf("NodeGetVolumeStats: %v", err)
	}
	if _, err := node.NodeStageVolume(context.Background(), &csipb.NodeStageVolumeRequest{}); err != nil {
		t.Fatalf("NodeStageVolume: %v", err)
	}
	if _, err := node.NodeUnstageVolume(context.Background(), &csipb.NodeUnstageVolumeRequest{}); err != nil {
		t.Fatalf("NodeUnstageVolume: %v", err)
	}
	info, _ := node.NodeGetInfo(context.Background(), &csipb.NodeGetInfoRequest{})
	if info.GetNodeId() != "node-1" {
		t.Fatalf("node info = %#v", info)
	}
	capabilities, _ := node.NodeGetCapabilities(context.Background(), &csipb.NodeGetCapabilitiesRequest{})
	if len(capabilities.GetCapabilities()) != 2 {
		t.Fatalf("node capabilities = %#v", capabilities)
	}
}

func bddTestNodeISCSIPublishAndFailures(t testing.TB) {
	fakeCommands(t)
	previous := iscsiInitiatorPath
	iscsiInitiatorPath = filepath.Join(t.TempDir(), "initiatorname.iscsi")
	t.Cleanup(func() { iscsiInitiatorPath = previous })
	node := NewNode("node-1", "iqn.test", "ext4")
	target := filepath.Join(t.TempDir(), "target")
	request := &csipb.NodePublishVolumeRequest{
		VolumeId: "vol-iscsi", TargetPath: target,
		PublishContext: map[string]string{
			"protocol": "iscsi", "target": "iqn.target", "portal": "127.0.0.1:3260",
			"lun": "0", "username": "user", "credential": "secret",
		},
		VolumeCapability: &csipb.VolumeCapability{
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{FsType: "ext4"}},
		},
	}
	if _, err := node.NodePublishVolume(context.Background(), request); err != nil {
		t.Fatalf("iSCSI NodePublishVolume: %v", err)
	}
	if _, err := node.NodePublishVolume(context.Background(), &csipb.NodePublishVolumeRequest{}); err == nil {
		t.Fatal("empty publish request did not fail")
	}
	if _, err := node.NodePublishVolume(context.Background(), &csipb.NodePublishVolumeRequest{
		VolumeId: "bad", TargetPath: target, PublishContext: map[string]string{"protocol": "unsupported"},
		VolumeCapability: &csipb.VolumeCapability{AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{}}},
	}); err == nil {
		t.Fatal("unsupported protocol did not fail")
	}
	if _, err := node.NodeUnpublishVolume(context.Background(), &csipb.NodeUnpublishVolumeRequest{}); err == nil {
		t.Fatal("empty unpublish request did not fail")
	}
	if _, err := node.NodeExpandVolume(context.Background(), &csipb.NodeExpandVolumeRequest{}); err == nil {
		t.Fatal("empty expand request did not fail")
	}
}

func bddTestNodeMiscellaneousPaths(t testing.TB) {
	fakeCommands(t)
	node := NewNode("node-1", "nqn.test", "ext4")
	if err := ensureDeviceNode("definitely-missing-kouja-device"); err == nil {
		t.Fatal("missing device node did not fail")
	}
	if iscsiSessionPresent(context.Background(), "iqn.target") {
		t.Fatal("empty fake session should not match")
	}
	if err := node.SetAgent("127.0.0.1:1", &tls.Config{}); err != nil {
		t.Fatalf("SetAgent: %v", err)
	}
	_ = node.agent.close()
	device, fsType, err := node.mountedDevice(context.Background(), "missing", "/tmp")
	if err != nil || device != "/dev/sda" || fsType != "ext4" {
		t.Fatalf("mountedDevice fallback = %q %q %v", device, fsType, err)
	}
	node.connections["xfs"] = connection{device: "/dev/null"}
	t.Setenv("FAKE_FSTYPE", "xfs")
	if _, err := node.NodeExpandVolume(context.Background(), &csipb.NodeExpandVolumeRequest{
		VolumeId: "xfs", VolumePath: "/tmp",
	}); err != nil {
		t.Fatalf("xfs expand: %v", err)
	}
	if _, _, err := node.mountedDevice(context.Background(), "no-connection", "/not-mounted"); err == nil {
		t.Fatal("unmounted lookup did not fail")
	}
	if _, err := node.credential(context.Background(), map[string]string{"volume_id": "vol"}); err == nil {
		t.Fatal("unconfigured credential did not fail")
	}
	if _, err := node.NodePublishVolume(context.Background(), &csipb.NodePublishVolumeRequest{
		VolumeId: "vol", TargetPath: filepath.Join(t.TempDir(), "target"),
	}); err == nil {
		t.Fatal("publish without capability did not fail")
	}
	if _, err := node.NodePublishVolume(context.Background(), &csipb.NodePublishVolumeRequest{
		VolumeId: "vol", TargetPath: filepath.Join(t.TempDir(), "target"),
		PublishContext:   map[string]string{"protocol": "isscsi"},
		VolumeCapability: &csipb.VolumeCapability{AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{}}},
	}); err == nil {
		t.Fatal("missing iSCSI fields did not fail")
	}

}

func bddTestNodeCredentialAndHelpers(t testing.TB) {
	fakeCommands(t)
	node := NewNode("node-1", "nqn.test", "ext4")
	node.agentEndpoint = "agent-1:9443"
	node.agentTLS = &tls.Config{}
	node.agent = &hostClient{volume: &fakeVolumeClient{credential: "secret"}}
	credential, err := node.credential(context.Background(), map[string]string{
		"endpoint": "agent-1:9443", "volume_id": "vol-1", "owner": "owner",
	})
	if err != nil || credential != "secret" {
		t.Fatalf("credential = %q, %v", credential, err)
	}
	if _, err := node.credential(context.Background(), map[string]string{}); err == nil {
		t.Fatal("missing volume ID did not fail")
	}
	values := map[string]string{"credential": "inline"}
	if credential, err := node.credential(context.Background(), values); err != nil || credential != "inline" {
		t.Fatalf("inline credential = %q, %v", credential, err)
	}
	if err := node.rescanDevice(context.Background(), "/dev/nvme0n1"); err != nil {
		t.Fatalf("rescan nvme: %v", err)
	}
	if err := node.rescanDevice(context.Background(), "/dev/sda"); err != nil {
		t.Fatalf("rescan scsi: %v", err)
	}
	if err := run(context.Background(), "sh", "-c", "exit 0"); err != nil {
		t.Fatalf("run: %v", err)
	}
	if output, err := commandOutput(context.Background(), "sh", "-c", "printf ok"); err != nil || output != "ok" {
		t.Fatalf("commandOutput = %q, %v", output, err)
	}
	if mounted, err := isMounted(context.Background(), filepath.Join(t.TempDir(), "missing")); err != nil || mounted {
		t.Fatalf("isMounted = %v, %v", mounted, err)
	}
	if _, _, err := node.mountedDevice(context.Background(), "missing", filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing mounted device did not fail")
	}
}

func bddTestNodeFilesystemAndWaitEdges(t testing.TB) {
	fakeCommands(t)
	node := NewNode("node-1", "nqn.test", "ext4")
	if err := ensureFilesystem(context.Background(), "/dev/null", "xfs"); err != nil {
		t.Fatalf("ensure xfs: %v", err)
	}
	if err := ensureFilesystem(context.Background(), "/dev/null", "btrfs"); err == nil {
		t.Fatal("unsupported filesystem did not fail")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := node.NodeGetVolumeStats(context.Background(), &csipb.NodeGetVolumeStatsRequest{VolumePath: file}); err != nil {
		t.Fatalf("file stats: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := waitForNVMeDevice(ctx, "127.0.0.1:4420", "nqn.other", "1"); err == nil {
		t.Fatal("canceled NVMe wait did not fail")
	}
	if err := run(context.Background(), "definitely-missing-command"); err == nil {
		t.Fatal("missing command did not fail")
	}
}

func bddTestNodeSetAgentAndNoop(t testing.TB) {
	node := NewNode("node-1", "nqn.test", "")
	if node.FsType != "ext4" {
		t.Fatalf("default fs type = %q", node.FsType)
	}
	if err := node.SetAgent("", nil); err != nil {
		t.Fatalf("empty SetAgent: %v", err)
	}
	if _, err := node.NodeExpandVolume(context.Background(), &csipb.NodeExpandVolumeRequest{}); err == nil {
		t.Fatal("empty expand request did not fail")
	}
	if _, err := node.NodeGetVolumeStats(context.Background(), &csipb.NodeGetVolumeStatsRequest{}); err == nil {
		t.Fatal("empty stats request did not fail")
	}
	if _, _, err := node.mountedDevice(context.Background(), "vol", "/not-mounted"); err == nil {
		t.Fatal("unmounted device lookup did not fail")
	}
}

func nodePublishRequest(volumeID, targetPath string, mode csipb.VolumeCapability_AccessMode_Mode) *csipb.NodePublishVolumeRequest {
	return &csipb.NodePublishVolumeRequest{
		VolumeId: volumeID, TargetPath: targetPath,
		PublishContext: map[string]string{
			"protocol": "iscsi", "target": "iqn.target", "portal": "127.0.0.1:3260",
			"lun": "0", "username": "user", "credential": "secret",
		},
		VolumeCapability: &csipb.VolumeCapability{
			AccessMode: &csipb.VolumeCapability_AccessMode{Mode: mode},
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{FsType: "ext4"}},
		},
	}
}

func TestNodePublishRejectsSecondPod(t *testing.T) {
	fakeCommands(t)
	previous := iscsiInitiatorPath
	iscsiInitiatorPath = filepath.Join(t.TempDir(), "initiatorname.iscsi")
	t.Cleanup(func() { iscsiInitiatorPath = previous })
	node := NewNode("node-1", "iqn.test", "ext4")
	statePath := filepath.Join(t.TempDir(), "connections.json")
	if err := node.SetStateFile(statePath); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(t.TempDir(), "first")
	second := filepath.Join(t.TempDir(), "second")

	volumeID := "vol-rwop"
	rwop := csipb.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER
	if _, err := node.NodePublishVolume(context.Background(), nodePublishRequest(volumeID, first, rwop)); err != nil {
		t.Fatalf("first publish: %v", err)
	}
	if _, err := node.NodePublishVolume(context.Background(), nodePublishRequest(volumeID, second, rwop)); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("second publish = %v, want FailedPrecondition", err)
	}
	node.mu.Lock()
	targetCount := len(node.targets[volumeID])
	node.mu.Unlock()
	if targetCount != 1 {
		t.Fatalf("target paths = %d, want 1", targetCount)
	}
	if _, err := node.NodeUnpublishVolume(context.Background(), &csipb.NodeUnpublishVolumeRequest{
		VolumeId: volumeID, TargetPath: first,
	}); err != nil {
		t.Fatalf("unpublish: %v", err)
	}
	if _, err := node.NodePublishVolume(context.Background(), nodePublishRequest(volumeID, second, rwop)); err != nil {
		t.Fatalf("publish after unpublish: %v", err)
	}

	for _, mode := range []csipb.VolumeCapability_AccessMode_Mode{
		csipb.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER,
		csipb.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
	} {
		if _, err := node.NodePublishVolume(context.Background(), nodePublishRequest(
			"vol-unsupported", second, mode,
		)); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("unsupported access mode %s publish = %v", mode, err)
		}
	}

	// Kubernetes sidecars still send the legacy SINGLE_NODE_WRITER capability
	// for ReadWriteOncePod volumes. Accept it without weakening single-pod
	// exclusivity.
	legacyVolume := "vol-rwo"
	legacyFirst := filepath.Join(t.TempDir(), "legacy-first")
	legacySecond := filepath.Join(t.TempDir(), "legacy-second")
	legacyMode := csipb.VolumeCapability_AccessMode_SINGLE_NODE_WRITER
	if _, err := node.NodePublishVolume(context.Background(), nodePublishRequest(
		legacyVolume, legacyFirst, legacyMode,
	)); err != nil {
		t.Fatalf("legacy-mode publish: %v", err)
	}
	if _, err := node.NodePublishVolume(context.Background(), nodePublishRequest(
		legacyVolume, legacySecond, legacyMode,
	)); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("second legacy-mode publish = %v, want FailedPrecondition", err)
	}

	// The owning target path survives a node plugin restart, so a new pod is
	// still rejected even if kubelet retries publish after the restart.
	restarted := NewNode("node-1", "iqn.test", "ext4")
	if err := restarted.SetStateFile(statePath); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.NodePublishVolume(context.Background(), nodePublishRequest(
		volumeID, first, rwop,
	)); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("publish from another pod after restart = %v", err)
	}
}

func TestISCSIAttachedDeviceStaysInTargetSection(t *testing.T) {
	output := `Target: iqn.other (non-flash)
	Host Number: 1	State: running
	scsi1 Channel 00 Id 0 Lun: 0
		Attached scsi disk sda		State: running
Target: iqn.target (non-flash)
	Host Number: 2	State: running
	scsi2 Channel 00 Id 0 Lun: 0
		Attached scsi disk sdb		State: running`

	if got := iscsiAttachedDevice(output, "iqn.target", "0"); got != "sdb" {
		t.Fatalf("target device = %q, want sdb", got)
	}
	if got := iscsiAttachedDevice(output, "iqn.target", "1"); got != "" {
		t.Fatalf("LUN mismatch returned %q, want empty", got)
	}
	if got := iscsiAttachedDevice(output, "iqn.missing", "0"); got != "" {
		t.Fatalf("unknown target returned %q, want empty", got)
	}
}

// A single target can export several LUNs, so honouring the requested one
// matters even when the target matches: EqualLogic-style sessions list the
// cache and data volumes side by side under one target.
func TestISCSIAttachedDeviceSelectsRequestedLUN(t *testing.T) {
	output := `Target: iqn.multi (non-flash)
	Host Number: 3	State: running
	scsi3 Channel 00 Id 0 Lun: 0
		Attached scsi disk sdb		State: running
	scsi4 Channel 00 Id 0 Lun: 1
		Attached scsi disk sdc		State: running`

	for lun, want := range map[string]string{"0": "sdb", "1": "sdc"} {
		if got := iscsiAttachedDevice(output, "iqn.multi", lun); got != want {
			t.Fatalf("lun %s device = %q, want %s", lun, got, want)
		}
	}
}

func TestNodeVolumeStatsHealthCondition(t *testing.T) {
	fakeCommands(t)
	t.Setenv("FAKE_MOUNTPOINT", "0")
	node := NewNode("node-1", "nqn.test", "ext4")
	target := t.TempDir()
	response, err := node.NodeGetVolumeStats(context.Background(), &csipb.NodeGetVolumeStatsRequest{VolumePath: target})
	if err != nil || response.GetVolumeCondition().GetAbnormal() {
		t.Fatalf("healthy stats = %#v, %v", response, err)
	}

	t.Setenv("FAKE_MOUNT_OPTIONS", "ro,relatime")
	response, err = node.NodeGetVolumeStats(context.Background(), &csipb.NodeGetVolumeStatsRequest{VolumePath: target})
	if err != nil || !response.GetVolumeCondition().GetAbnormal() ||
		!strings.Contains(response.GetVolumeCondition().GetMessage(), "read-only") {
		t.Fatalf("read-only stats = %#v, %v", response, err)
	}
	t.Setenv("FAKE_MOUNT_OPTIONS", "rw,relatime")
	t.Setenv("FAKE_MOUNT_SOURCE", "/dev/definitely-missing")
	response, err = node.NodeGetVolumeStats(context.Background(), &csipb.NodeGetVolumeStatsRequest{VolumePath: target})
	if err != nil || !response.GetVolumeCondition().GetAbnormal() ||
		!strings.Contains(response.GetVolumeCondition().GetMessage(), "backing device") {
		t.Fatalf("missing device stats = %#v, %v", response, err)
	}

	missing := filepath.Join(t.TempDir(), "missing")
	response, err = node.NodeGetVolumeStats(context.Background(), &csipb.NodeGetVolumeStatsRequest{VolumePath: missing})
	if err != nil || !response.GetVolumeCondition().GetAbnormal() {
		t.Fatalf("missing stats = %#v, %v", response, err)
	}
}

func TestNodeConnectionStateSurvivesRestart(t *testing.T) {
	fakeCommands(t)
	previous := iscsiInitiatorPath
	iscsiInitiatorPath = filepath.Join(t.TempDir(), "initiatorname.iscsi")
	t.Cleanup(func() { iscsiInitiatorPath = previous })

	statePath := filepath.Join(t.TempDir(), "connections.json")
	node := NewNode("node-1", "iqn.test", "ext4")
	if err := node.SetStateFile(statePath); err != nil {
		t.Fatalf("SetStateFile: %v", err)
	}
	target := filepath.Join(t.TempDir(), "target")
	request := &csipb.NodePublishVolumeRequest{
		VolumeId: "vol-iscsi", TargetPath: target,
		PublishContext: map[string]string{
			"protocol": "iscsi", "target": "iqn.target", "portal": "127.0.0.1:3260",
			"lun": "0", "username": "user", "credential": "secret",
		},
		VolumeCapability: &csipb.VolumeCapability{
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{FsType: "ext4"}},
		},
	}
	if _, err := node.NodePublishVolume(context.Background(), request); err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}

	restarted := NewNode("node-1", "iqn.test", "ext4")
	if err := restarted.SetStateFile(statePath); err != nil {
		t.Fatalf("reload state: %v", err)
	}
	restarted.mu.Lock()
	connection, found := restarted.connections["vol-iscsi"]
	restarted.mu.Unlock()
	if !found || connection.target != "iqn.target" || connection.portal != "127.0.0.1:3260" {
		t.Fatalf("reloaded connection = %#v, found %v", connection, found)
	}
	if _, err := restarted.NodeUnpublishVolume(context.Background(), &csipb.NodeUnpublishVolumeRequest{
		VolumeId: "vol-iscsi", TargetPath: target,
	}); err != nil {
		t.Fatalf("NodeUnpublishVolume after restart: %v", err)
	}
	data, err := os.ReadFile(statePath) //nolint:gosec // test-owned temporary state file
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "vol-iscsi") {
		t.Fatalf("connection state was not removed: %s", data)
	}
}

func writeConnectionState(t testing.TB, path, volumeID string, attached connection) {
	t.Helper()
	stored := storedConnection{
		Protocol: attached.protocol, Target: attached.target, Portal: attached.portal,
		LUN: attached.lun, Device: attached.device,
	}
	data, err := json.Marshal(map[string]storedConnection{volumeID: stored})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileConnectionsRelogsManualISCSISession(t *testing.T) {
	fakeCommands(t)
	statePath := filepath.Join(t.TempDir(), "connections.json")
	writeConnectionState(t, statePath, "vol-iscsi", connection{
		protocol: "iscsi", target: "iqn.target", portal: "127.0.0.1:3260",
		lun: "0", device: "/dev/old-device",
	})
	logPath := filepath.Join(t.TempDir(), "iscsi.log")
	t.Setenv("FAKE_ISCSI_LOG", logPath)

	node := NewNode("node-1", "iqn.test", "ext4")
	if err := node.SetStateFile(statePath); err != nil {
		t.Fatalf("SetStateFile: %v", err)
	}
	node.ReconcileConnections(context.Background())

	logged, err := os.ReadFile(logPath) //nolint:gosec // test-owned temporary log
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "--login") {
		t.Fatalf("manual session was not logged in: %s", logged)
	}
	node.mu.Lock()
	attached := node.connections["vol-iscsi"]
	node.mu.Unlock()
	if attached.device != "/dev/null" {
		t.Fatalf("reconciled device = %q, want /dev/null", attached.device)
	}
	persisted, err := os.ReadFile(statePath) //nolint:gosec // test-owned temporary state file
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(persisted), "/dev/null") {
		t.Fatalf("reconciled device was not persisted: %s", persisted)
	}
}

func TestReconcileConnectionsSkipsAutomaticAndPresentSessions(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"automatic startup": {"FAKE_ISCSI_STARTUP": "automatic"},
		"present session":   {"FAKE_ISCSI_SESSION": "tcp: [1] 127.0.0.1:3260,1 iqn.target (non-flash)"},
	} {
		t.Run(name, func(t *testing.T) {
			fakeCommands(t)
			statePath := filepath.Join(t.TempDir(), "connections.json")
			writeConnectionState(t, statePath, "vol-iscsi", connection{
				protocol: "iscsi", target: "iqn.target", portal: "127.0.0.1:3260",
				lun: "0", device: "/dev/null",
			})
			logPath := filepath.Join(t.TempDir(), "iscsi.log")
			t.Setenv("FAKE_ISCSI_LOG", logPath)
			for key, value := range env {
				t.Setenv(key, value)
			}
			node := NewNode("node-1", "iqn.test", "ext4")
			if err := node.SetStateFile(statePath); err != nil {
				t.Fatalf("SetStateFile: %v", err)
			}
			node.ReconcileConnections(context.Background())

			if logged, err := os.ReadFile(logPath); err == nil && strings.Contains(string(logged), "--login") { //nolint:gosec // test-owned temporary log
				t.Fatalf("session should not be logged in: %s", logged)
			}
		})
	}
}
