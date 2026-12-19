package csi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
)

func sharedISCSIPublishRequest(volumeID, target string) *csipb.NodePublishVolumeRequest {
	return &csipb.NodePublishVolumeRequest{
		VolumeId: volumeID, TargetPath: target,
		PublishContext: map[string]string{
			"protocol": "iscsi", "target": "iqn.target", "portal": "127.0.0.1:3260",
			"lun": "0", "username": "user", "credential": "secret",
		},
		VolumeCapability: &csipb.VolumeCapability{
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{FsType: "ext4"}},
		},
	}
}

func useTempISCSIInitiator(t testing.TB) {
	t.Helper()
	previous := iscsiInitiatorPath
	iscsiInitiatorPath = filepath.Join(t.TempDir(), "initiatorname.iscsi")
	t.Cleanup(func() { iscsiInitiatorPath = previous })
}

func readISCSILog(t testing.TB, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test-owned temporary log
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return string(data)
}

func TestNodePublishSharedISCSIVolumeReusesSessionAndRefcountsTargets(t *testing.T) {
	fakeCommands(t)
	useTempISCSIInitiator(t)
	logPath := filepath.Join(t.TempDir(), "iscsi.log")
	t.Setenv("FAKE_ISCSI_LOG", logPath)
	t.Setenv("FAKE_ISCSI_SESSION", "tcp: [1] 127.0.0.1:3260,1 iqn.target (non-flash)")
	statePath := filepath.Join(t.TempDir(), "connections.json")

	node := NewNode("node-1", "iqn.test", "ext4")
	if err := node.SetStateFile(statePath); err != nil {
		t.Fatalf("SetStateFile: %v", err)
	}
	targetA := filepath.Join(t.TempDir(), "pod-a")
	targetB := filepath.Join(t.TempDir(), "pod-b")
	ctx := context.Background()
	for _, target := range []string{targetA, targetB} {
		if _, err := node.NodePublishVolume(ctx, sharedISCSIPublishRequest("vol-shared", target)); err != nil {
			t.Fatalf("NodePublishVolume(%s): %v", target, err)
		}
	}
	if log := readISCSILog(t, logPath); strings.Count(log, "--login") != 1 {
		t.Fatalf("expected one iSCSI login for two pods, got:\n%s", log)
	}

	var stored map[string]storedConnection
	data, err := os.ReadFile(statePath) //nolint:gosec // test-owned temporary state file
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if got := stored["vol-shared"].Targets; len(got) != 2 {
		t.Fatalf("persisted targets = %#v, want two target paths", got)
	}

	restarted := NewNode("node-1", "iqn.test", "ext4")
	if err := restarted.SetStateFile(statePath); err != nil {
		t.Fatalf("reload state: %v", err)
	}
	t.Setenv("FAKE_MOUNTPOINT", "0")
	if _, err := restarted.NodeUnpublishVolume(ctx, &csipb.NodeUnpublishVolumeRequest{
		VolumeId: "vol-shared", TargetPath: targetA,
	}); err != nil {
		t.Fatalf("unpublish pod A: %v", err)
	}
	if log := readISCSILog(t, logPath); strings.Contains(log, "--logout") {
		t.Fatalf("session was logged out while pod B was still mounted:\n%s", log)
	}
	restarted.mu.Lock()
	attached, found := restarted.connections["vol-shared"]
	restarted.mu.Unlock()
	if !found || len(attached.targets) != 1 || !attached.hasTarget(targetB) {
		t.Fatalf("connection after first unpublish = %#v, found %v", attached, found)
	}

	if _, err := restarted.NodeUnpublishVolume(ctx, &csipb.NodeUnpublishVolumeRequest{
		VolumeId: "vol-shared", TargetPath: targetB,
	}); err != nil {
		t.Fatalf("unpublish pod B: %v", err)
	}
	if log := readISCSILog(t, logPath); strings.Count(log, "--logout") != 1 {
		t.Fatalf("expected one iSCSI logout after last pod, got:\n%s", log)
	}
	data, err = os.ReadFile(statePath) //nolint:gosec // test-owned temporary state file
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "vol-shared") {
		t.Fatalf("connection state was not removed after last unpublish: %s", data)
	}
}

func TestNodePublishSharedISCSIVolumeConcurrent(t *testing.T) {
	fakeCommands(t)
	useTempISCSIInitiator(t)
	logPath := filepath.Join(t.TempDir(), "iscsi.log")
	t.Setenv("FAKE_ISCSI_LOG", logPath)
	t.Setenv("FAKE_ISCSI_SESSION", "tcp: [1] 127.0.0.1:3260,1 iqn.target (non-flash)")
	statePath := filepath.Join(t.TempDir(), "connections.json")
	node := NewNode("node-1", "iqn.test", "ext4")
	if err := node.SetStateFile(statePath); err != nil {
		t.Fatalf("SetStateFile: %v", err)
	}
	targets := []string{
		filepath.Join(t.TempDir(), "pod-a"),
		filepath.Join(t.TempDir(), "pod-b"),
	}
	ctx := context.Background()
	var group sync.WaitGroup
	errs := make(chan error, len(targets))
	for _, target := range targets {
		group.Add(1)
		go func(target string) {
			defer group.Done()
			_, err := node.NodePublishVolume(ctx, sharedISCSIPublishRequest("vol-shared", target))
			errs <- err
		}(target)
	}
	group.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent NodePublishVolume: %v", err)
		}
	}
	if log := readISCSILog(t, logPath); strings.Count(log, "--login") != 1 {
		t.Fatalf("expected one iSCSI login for concurrent pods, got:\n%s", log)
	}
	node.mu.Lock()
	attached := node.connections["vol-shared"]
	node.mu.Unlock()
	if len(attached.targets) != len(targets) {
		t.Fatalf("tracked targets = %#v, want %d paths", attached.targets, len(targets))
	}
}

func TestNodeLoadsLegacyConnectionTargetsFromMountInfo(t *testing.T) {
	fakeCommands(t)
	statePath := filepath.Join(t.TempDir(), "connections.json")
	writeConnectionState(t, statePath, "vol-legacy", connection{
		protocol: "iscsi", target: "iqn.target", portal: "127.0.0.1:3260",
		lun: "0", device: "/dev/null",
	})
	mountPoint := "/var/lib/kubelet/pods/legacy/volumes/kubernetes.io~csi/pvc-legacy/mount"
	infoPath := filepath.Join(t.TempDir(), "mountinfo")
	line := "100 1 1:3 / " + mountPoint + " rw,relatime shared:1 - ext4 /dev/null rw\n"
	if err := os.WriteFile(infoPath, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	previousMountInfoPath := mountInfoPath
	mountInfoPath = infoPath
	t.Cleanup(func() { mountInfoPath = previousMountInfoPath })

	node := NewNode("node-1", "iqn.test", "ext4")
	if err := node.SetStateFile(statePath); err != nil {
		t.Fatalf("SetStateFile: %v", err)
	}
	node.mu.Lock()
	attached, found := node.connections["vol-legacy"]
	node.mu.Unlock()
	if !found || !attached.hasTarget(mountPoint) {
		t.Fatalf("backfilled connection = %#v, found %v", attached, found)
	}
	data, err := os.ReadFile(statePath) //nolint:gosec // test-owned temporary state file
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), mountPoint) {
		t.Fatalf("backfilled target path was not persisted: %s", data)
	}
}

func TestNodeUnpublishAdoptsUntrackedDeviceMounts(t *testing.T) {
	fakeCommands(t)
	logPath := filepath.Join(t.TempDir(), "iscsi.log")
	t.Setenv("FAKE_ISCSI_LOG", logPath)
	statePath := filepath.Join(t.TempDir(), "connections.json")
	currentTarget := "/var/lib/kubelet/pods/current/volumes/kubernetes.io~csi/pvc-current/mount"
	otherTarget := "/var/lib/kubelet/pods/other/volumes/kubernetes.io~csi/pvc-other/mount"
	infoPath := filepath.Join(t.TempDir(), "mountinfo")
	line := "100 1 1:3 / " + otherTarget + " rw,relatime shared:1 - ext4 /dev/null rw\n"
	if err := os.WriteFile(infoPath, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	previousMountInfoPath := mountInfoPath
	mountInfoPath = infoPath
	t.Cleanup(func() { mountInfoPath = previousMountInfoPath })

	stored := storedConnection{
		Protocol: "iscsi", Target: "iqn.target", Portal: "127.0.0.1:3260",
		LUN: "0", Device: "/dev/null", Targets: []string{currentTarget},
	}
	data, err := json.Marshal(map[string]storedConnection{"vol-shared": stored})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	node := NewNode("node-1", "iqn.test", "ext4")
	if err := node.SetStateFile(statePath); err != nil {
		t.Fatalf("SetStateFile: %v", err)
	}
	if _, err := node.NodeUnpublishVolume(context.Background(), &csipb.NodeUnpublishVolumeRequest{
		VolumeId: "vol-shared", TargetPath: currentTarget,
	}); err != nil {
		t.Fatalf("NodeUnpublishVolume: %v", err)
	}
	if log := readISCSILog(t, logPath); strings.Contains(log, "--logout") {
		t.Fatalf("session was logged out while untracked target was mounted:\n%s", log)
	}
	node.mu.Lock()
	attached, found := node.connections["vol-shared"]
	node.mu.Unlock()
	if !found || len(attached.targets) != 1 || !attached.hasTarget(otherTarget) {
		t.Fatalf("connection after adopting untracked mount = %#v, found %v", attached, found)
	}
	if _, err := node.NodeUnpublishVolume(context.Background(), &csipb.NodeUnpublishVolumeRequest{
		VolumeId: "vol-shared", TargetPath: otherTarget,
	}); err != nil {
		t.Fatalf("NodeUnpublishVolume(other): %v", err)
	}
	if log := readISCSILog(t, logPath); strings.Count(log, "--logout") != 1 {
		t.Fatalf("expected logout after last target, got:\n%s", log)
	}
}

func TestMountInfoFieldUnescape(t *testing.T) {
	if got := unescapeMountInfoField(`/var/lib/kubelet/a\040b\134c`); got != `/var/lib/kubelet/a b\c` {
		t.Fatalf("unescape = %q", got)
	}
}

func TestValidateVolumeCapabilitiesAcceptsReadWriteOncePod(t *testing.T) {
	controller := &Controller{}
	response, err := controller.ValidateVolumeCapabilities(context.Background(), &csipb.ValidateVolumeCapabilitiesRequest{
		VolumeId: "v1:host-1:resource-1",
		VolumeCapabilities: []*csipb.VolumeCapability{{
			AccessMode: &csipb.VolumeCapability_AccessMode{Mode: csipb.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER},
			AccessType: &csipb.VolumeCapability_Mount{Mount: &csipb.VolumeCapability_MountVolume{}},
		}},
	})
	if err != nil || response.GetConfirmed() == nil {
		t.Fatalf("ReadWriteOncePod validation = %#v, %v", response, err)
	}
}
