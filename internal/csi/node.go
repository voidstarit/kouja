package csi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	koujav1 "github.com/voidstarit/kouja/gen/kouja/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type connection struct {
	protocol string
	target   string
	portal   string
	lun      string
	device   string
	// targets contains every pod target path currently mounted from this
	// device on the node. A single iSCSI session or NVMe controller can serve
	// several pods on the same node, so the connection must outlive the first
	// pod that unpublishes it.
	targets map[string]struct{}
}

func (value *connection) addTarget(path string) {
	if value.targets == nil {
		value.targets = map[string]struct{}{}
	}
	value.targets[path] = struct{}{}
}

func (value *connection) removeTarget(path string) {
	delete(value.targets, path)
}

func (value connection) hasTarget(path string) bool {
	_, exists := value.targets[path]
	return exists
}

func (value connection) targetPaths() []string {
	if len(value.targets) == 0 {
		return nil
	}
	paths := make([]string, 0, len(value.targets))
	for path := range value.targets {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func (value connection) copyTargets() map[string]struct{} {
	if len(value.targets) == 0 {
		return nil
	}
	targets := make(map[string]struct{}, len(value.targets))
	for path := range value.targets {
		targets[path] = struct{}{}
	}
	return targets
}

func sameConnection(left, right connection) bool {
	return left.protocol == right.protocol &&
		left.target == right.target &&
		left.portal == right.portal &&
		left.lun == right.lun
}

type Node struct {
	csipb.UnimplementedNodeServer

	NodeID    string
	Initiator string
	FsType    string

	mu          sync.Mutex
	connections map[string]connection
	volumeLocks map[string]*sync.Mutex
	stateFile   string

	agentEndpoint string
	agentTLS      *tls.Config
	agent         *hostClient
}

func NewNode(nodeID, initiator, fsType string) *Node {
	if fsType == "" {
		fsType = "ext4"
	}
	return &Node{
		NodeID: nodeID, Initiator: initiator, FsType: fsType,
		connections: map[string]connection{}, volumeLocks: map[string]*sync.Mutex{},
	}
}

func (node *Node) lockVolume(volumeID string) func() {
	node.mu.Lock()
	if node.volumeLocks == nil {
		node.volumeLocks = map[string]*sync.Mutex{}
	}
	lock := node.volumeLocks[volumeID]
	if lock == nil {
		lock = &sync.Mutex{}
		node.volumeLocks[volumeID] = lock
	}
	node.mu.Unlock()
	lock.Lock()
	return lock.Unlock
}

// SetStateFile makes the node plugin persist its iSCSI/NVMe connection map so
// NodeUnpublishVolume can still log out and delete the node entry after the
// plugin process restarts. The file lives on the host via the kubelet mount.
func (node *Node) SetStateFile(path string) error {
	node.mu.Lock()
	defer node.mu.Unlock()
	node.stateFile = strings.TrimSpace(path)
	if node.stateFile == "" {
		return nil
	}
	data, err := os.ReadFile(node.stateFile) //nolint:gosec // operator-configured state file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("csi: read connection state: %w", err)
	}
	var stored map[string]storedConnection
	if err := json.Unmarshal(data, &stored); err != nil {
		return fmt.Errorf("csi: decode connection state: %w", err)
	}
	backfilled := false
	for volumeID, value := range stored {
		attached := value.connection()
		if len(attached.targets) == 0 && attached.device != "" {
			// State written before target paths were tracked still describes a
			// volume that may be mounted by one or more existing pods. Recover
			// those mounts from mountinfo so the first pod to unpublish does
			// not tear down a session still used by another pod.
			for _, target := range mountedPathsForDevice(attached.device) {
				attached.addTarget(target)
			}
			if len(attached.targets) > 0 {
				backfilled = true
			}
		}
		node.connections[volumeID] = attached
	}
	if backfilled {
		if err := node.persistConnectionsLocked(); err != nil {
			slog.Warn("failed to persist recovered CSI target paths", "error", err)
		}
	}
	return nil
}

type storedConnection struct {
	Protocol string   `json:"protocol"`
	Target   string   `json:"target"`
	Portal   string   `json:"portal"`
	LUN      string   `json:"lun"`
	Device   string   `json:"device"`
	Targets  []string `json:"targets,omitempty"`
}

func (value storedConnection) connection() connection {
	attached := connection{
		protocol: value.Protocol, target: value.Target, portal: value.Portal,
		lun: value.LUN, device: value.Device,
	}
	for _, target := range value.Targets {
		if target != "" {
			attached.addTarget(target)
		}
	}
	return attached
}

func (node *Node) persistConnectionsLocked() error {
	if node.stateFile == "" {
		return nil
	}
	stored := make(map[string]storedConnection, len(node.connections))
	for volumeID, value := range node.connections {
		stored[volumeID] = storedConnection{
			Protocol: value.protocol, Target: value.target, Portal: value.portal,
			LUN: value.lun, Device: value.device, Targets: value.targetPaths(),
		}
	}
	data, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("csi: encode connection state: %w", err)
	}
	directory := filepath.Dir(node.stateFile)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("csi: create connection state directory: %w", err)
	}
	temp, err := os.CreateTemp(directory, ".connections-*")
	if err != nil {
		return fmt.Errorf("csi: create connection state file: %w", err)
	}
	tempPath := temp.Name()
	cleanup := func() {
		_ = temp.Close()
		_ = os.Remove(tempPath)
	}
	if err := temp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := temp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, node.stateFile); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return nil
}

// SetAgent configures the node plugin's own mTLS client to the agent. The
// publish context supplies the current agent endpoint; this client is used to
// fetch the credential through a per-node grant.
func (node *Node) SetAgent(endpoint string, tlsConfig *tls.Config) error {
	node.agentEndpoint = strings.TrimSpace(endpoint)
	node.agentTLS = tlsConfig
	if node.agentEndpoint == "" || tlsConfig == nil {
		return nil
	}
	client, err := dialHost(node.agentEndpoint, tlsConfig)
	if err != nil {
		return err
	}
	node.agent = client
	return nil
}

func (node *Node) NodeGetInfo(context.Context, *csipb.NodeGetInfoRequest) (*csipb.NodeGetInfoResponse, error) {
	return &csipb.NodeGetInfoResponse{NodeId: node.NodeID}, nil
}

func (node *Node) NodeGetCapabilities(context.Context, *csipb.NodeGetCapabilitiesRequest) (*csipb.NodeGetCapabilitiesResponse, error) {
	return &csipb.NodeGetCapabilitiesResponse{
		Capabilities: []*csipb.NodeServiceCapability{
			{
				Type: &csipb.NodeServiceCapability_Rpc{Rpc: &csipb.NodeServiceCapability_RPC{
					Type: csipb.NodeServiceCapability_RPC_GET_VOLUME_STATS,
				}},
			},
			{
				Type: &csipb.NodeServiceCapability_Rpc{Rpc: &csipb.NodeServiceCapability_RPC{
					Type: csipb.NodeServiceCapability_RPC_EXPAND_VOLUME,
				}},
			},
		},
	}, nil
}

func (node *Node) NodeStageVolume(context.Context, *csipb.NodeStageVolumeRequest) (*csipb.NodeStageVolumeResponse, error) {
	return &csipb.NodeStageVolumeResponse{}, nil
}

func (node *Node) NodeUnstageVolume(context.Context, *csipb.NodeUnstageVolumeRequest) (*csipb.NodeUnstageVolumeResponse, error) {
	return &csipb.NodeUnstageVolumeResponse{}, nil
}

func publishProtocol(request *csipb.NodePublishVolumeRequest) string {
	protocol := request.GetPublishContext()["protocol"]
	if protocol == "" {
		protocol = request.GetVolumeContext()["protocol"]
	}
	switch strings.ToLower(protocol) {
	case "", "iscsi":
		return "iscsi"
	case "nvme", "nvme-tcp", "nvme_tcp":
		return "nvme-tcp"
	default:
		return strings.ToLower(protocol)
	}
}

func connectionMatchesPublish(attached connection, protocol string, request *csipb.NodePublishVolumeRequest) bool {
	if attached.protocol != protocol {
		return false
	}
	values := request.GetPublishContext()
	if attached.target != values["target"] || attached.portal != values["portal"] {
		return false
	}
	if protocol == "nvme-tcp" {
		nsid := values["nsid"]
		if nsid == "" {
			nsid = "1"
		}
		return attached.lun == nsid
	}
	return attached.lun == values["lun"]
}

func (node *Node) reusableConnection(ctx context.Context, volumeID, protocol string, request *csipb.NodePublishVolumeRequest) (connection, bool) {
	node.mu.Lock()
	attached, found := node.connections[volumeID]
	node.mu.Unlock()
	if !found || attached.device == "" || !connectionMatchesPublish(attached, protocol, request) {
		return connection{}, false
	}
	if _, err := os.Stat(attached.device); err != nil {
		// The device disappeared after a session loss; reconnect instead of
		// mounting a stale path.
		return connection{}, false
	}
	if protocol == "iscsi" && !iscsiSessionPresent(ctx, attached.target) {
		return connection{}, false
	}
	attached.targets = attached.copyTargets()
	return attached, true
}

func (node *Node) recordMountedTarget(request *csipb.NodePublishVolumeRequest, protocol string) error {
	node.mu.Lock()
	defer node.mu.Unlock()
	attached, found := node.connections[request.GetVolumeId()]
	if !found || attached.device == "" || !connectionMatchesPublish(attached, protocol, request) {
		return nil
	}
	attached.targets = attached.copyTargets()
	attached.addTarget(request.GetTargetPath())
	node.connections[request.GetVolumeId()] = attached
	return node.persistConnectionsLocked()
}

func (node *Node) NodePublishVolume(ctx context.Context, request *csipb.NodePublishVolumeRequest) (*csipb.NodePublishVolumeResponse, error) {
	if request.GetVolumeId() == "" || request.GetTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id and target_path are required")
	}
	if request.GetVolumeCapability().GetMount() == nil {
		return nil, status.Error(codes.InvalidArgument, "only mount volumes are supported")
	}
	protocol := publishProtocol(request)
	unlock := node.lockVolume(request.GetVolumeId())
	defer unlock()

	mounted, err := isMounted(ctx, request.GetTargetPath())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if mounted {
		if recordErr := node.recordMountedTarget(request, protocol); recordErr != nil {
			slog.Warn("failed to persist CSI target path for mounted volume",
				"volume_id", request.GetVolumeId(), "error", recordErr)
		}
		return &csipb.NodePublishVolumeResponse{}, nil
	}
	attached, reused := node.reusableConnection(ctx, request.GetVolumeId(), protocol, request)
	if !reused {
		switch protocol {
		case "iscsi":
			attached, err = node.connectISCSI(ctx, request)
		case "nvme-tcp":
			attached, err = node.connectNVMe(ctx, request)
		default:
			return nil, status.Errorf(codes.Unimplemented, "node publish for protocol %q is not implemented", protocol)
		}
		if err != nil {
			return nil, err
		}
	}
	fsType := request.GetVolumeCapability().GetMount().GetFsType()
	if fsType == "" {
		fsType = request.GetVolumeContext()["fsType"]
	}
	if fsType == "" {
		fsType = node.FsType
	}
	if err := ensureFilesystem(ctx, attached.device, fsType); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := os.MkdirAll(request.GetTargetPath(), 0o750); err != nil {
		return nil, status.Error(codes.Internal, fmt.Sprintf("create target path: %v", err))
	}
	args := []string{"-t", fsType}
	if request.GetReadonly() {
		args = append(args, "-o", "ro")
	}
	args = append(args, attached.device, request.GetTargetPath())
	node.mu.Lock()
	current, found := node.connections[request.GetVolumeId()]
	if found && sameConnection(current, attached) {
		attached.targets = current.copyTargets()
	}
	attached.addTarget(request.GetTargetPath())
	node.connections[request.GetVolumeId()] = attached
	persistErr := node.persistConnectionsLocked()
	node.mu.Unlock()
	if persistErr != nil {
		return nil, status.Error(codes.Internal, fmt.Sprintf("persist connection state: %v", persistErr))
	}
	if err := run(ctx, "mount", args...); err != nil {
		return nil, status.Error(codes.Internal, fmt.Sprintf("mount %s: %v", attached.device, err))
	}
	return &csipb.NodePublishVolumeResponse{}, nil
}

func disconnectConnection(ctx context.Context, attached connection) {
	switch attached.protocol {
	case "nvme-tcp", "nvme", "nvme_tcp":
		_ = run(ctx, "nvme", "disconnect", "-n", attached.target)
	default:
		_ = run(ctx, "iscsiadm", "-m", "node", "-T", attached.target, "-p", attached.portal, "--logout")
		_ = run(ctx, "iscsiadm", "-m", "node", "-T", attached.target, "-p", attached.portal, "-o", "delete")
	}
}

func (node *Node) NodeUnpublishVolume(ctx context.Context, request *csipb.NodeUnpublishVolumeRequest) (*csipb.NodeUnpublishVolumeResponse, error) {
	if request.GetVolumeId() == "" || request.GetTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id and target_path are required")
	}
	unlock := node.lockVolume(request.GetVolumeId())
	defer unlock()
	if mounted, err := isMounted(ctx, request.GetTargetPath()); err == nil && mounted {
		if err := run(ctx, "umount", request.GetTargetPath()); err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("unmount target: %v", err))
		}
	}
	node.mu.Lock()
	attached, found := node.connections[request.GetVolumeId()]
	if !found {
		node.mu.Unlock()
		return &csipb.NodeUnpublishVolumeResponse{}, nil
	}
	attached.targets = attached.copyTargets()
	attached.removeTarget(request.GetTargetPath())
	if len(attached.targets) == 0 {
		// A state file written by an older release has no target paths, and a
		// crashed plugin may have lost one. If the same block device is still
		// mounted anywhere else, keep the session alive and adopt those paths.
		for _, target := range mountedPathsForDevice(attached.device) {
			if filepath.Clean(target) == filepath.Clean(request.GetTargetPath()) {
				continue
			}
			attached.addTarget(target)
		}
	}
	if len(attached.targets) > 0 {
		node.connections[request.GetVolumeId()] = attached
		persistErr := node.persistConnectionsLocked()
		node.mu.Unlock()
		if persistErr != nil {
			slog.Warn("failed to persist CSI connection state", "error", persistErr)
		}
		return &csipb.NodeUnpublishVolumeResponse{}, nil
	}
	delete(node.connections, request.GetVolumeId())
	persistErr := node.persistConnectionsLocked()
	node.mu.Unlock()
	if persistErr != nil {
		slog.Warn("failed to persist CSI connection state", "error", persistErr)
	}
	disconnectConnection(ctx, attached)
	return &csipb.NodeUnpublishVolumeResponse{}, nil
}

// ReconcileConnections re-logs in iSCSI sessions that this plugin previously
// established but that open-iscsi will not restore by itself. Sessions whose
// node.startup is automatic are left to iscsid; sessions whose startup is
// manual otherwise stay down after a storage outage even though the volume is
// still mounted, because kubelet only calls NodePublishVolume for new
// attachments and the plugin only logs in from that path.
//
// The stored node record already holds the CHAP credentials, so reconnecting
// does not need the agent credential grant. The connection state file is
// written by NodePublishVolume, so a plugin restart can recover the targets
// without a fresh NodeStageVolume/NodePublishVolume call.
func (node *Node) ReconcileConnections(ctx context.Context) {
	type recorded struct {
		volumeID string
		attached connection
	}
	node.mu.Lock()
	connections := make([]recorded, 0, len(node.connections))
	for volumeID, attached := range node.connections {
		if attached.protocol == "iscsi" {
			connections = append(connections, recorded{volumeID: volumeID, attached: attached})
		}
	}
	node.mu.Unlock()
	if len(connections) == 0 {
		return
	}

	slog.Info("reconciling CSI iSCSI connections", "volumes", len(connections))
	var group sync.WaitGroup
	limit := make(chan struct{}, 4)
	for _, item := range connections {
		group.Add(1)
		go func(item recorded) {
			defer group.Done()
			limit <- struct{}{}
			defer func() { <-limit }()
			node.reconcileISCSI(ctx, item.volumeID, item.attached)
		}(item)
	}
	group.Wait()
}

func (node *Node) reconcileISCSI(ctx context.Context, volumeID string, attached connection) {
	if !node.connectionCurrent(volumeID, attached) {
		return
	}
	if iscsiSessionPresent(ctx, attached.target) {
		return
	}
	manual, err := iscsiStartupManual(ctx, attached.target, attached.portal)
	if err != nil {
		slog.Warn("CSI iSCSI startup state unavailable", "volume_id", volumeID,
			"target", attached.target, "portal", attached.portal, "error", err)
		return
	}
	if !manual {
		return
	}
	if !node.connectionCurrent(volumeID, attached) {
		return
	}
	slog.Info("reconnecting manual iSCSI session", "volume_id", volumeID,
		"target", attached.target, "portal", attached.portal)
	if err := run(ctx, "iscsiadm", "-m", "node", "-T", attached.target, "-p", attached.portal, "--login"); err != nil {
		// A concurrent login (or a retry after a partial success) can report an
		// error even though the session is now up.
		if !iscsiSessionPresent(ctx, attached.target) {
			slog.Warn("CSI iSCSI reconnect failed", "volume_id", volumeID,
				"target", attached.target, "portal", attached.portal, "error", err)
			return
		}
	}
	device, err := waitForISCSIDevice(ctx, attached.portal, attached.target, attached.lun)
	if err != nil {
		slog.Warn("CSI iSCSI device did not return after reconnect", "volume_id", volumeID,
			"target", attached.target, "portal", attached.portal, "error", err)
		return
	}

	node.mu.Lock()
	current, found := node.connections[volumeID]
	if found && sameConnection(current, attached) {
		current.device = device
		node.connections[volumeID] = current
		if err := node.persistConnectionsLocked(); err != nil {
			slog.Warn("failed to persist CSI connection state after reconnect",
				"volume_id", volumeID, "error", err)
		}
	} else {
		found = false
	}
	node.mu.Unlock()
	if !found {
		// Unpublish removed the volume while the login was in flight. Do not
		// leave a session behind for a volume that is no longer attached.
		_ = run(ctx, "iscsiadm", "-m", "node", "-T", attached.target, "-p", attached.portal, "--logout")
		return
	}
	slog.Info("reconnected manual iSCSI session", "volume_id", volumeID,
		"target", attached.target, "device", device)
}

func (node *Node) connectionCurrent(volumeID string, expected connection) bool {
	node.mu.Lock()
	defer node.mu.Unlock()
	current, found := node.connections[volumeID]
	return found && current.protocol == expected.protocol &&
		current.target == expected.target && current.portal == expected.portal
}

func (node *Node) NodeExpandVolume(ctx context.Context, request *csipb.NodeExpandVolumeRequest) (*csipb.NodeExpandVolumeResponse, error) {
	if request.GetVolumeId() == "" || request.GetVolumePath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id and volume_path are required")
	}
	device, fsType, err := node.mountedDevice(ctx, request.GetVolumeId(), request.GetVolumePath())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := node.rescanDevice(ctx, device); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	switch strings.ToLower(fsType) {
	case "xfs":
		if err := run(ctx, "xfs_growfs", request.GetVolumePath()); err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("grow XFS: %v", err))
		}
	case "ext4", "ext3", "ext2", "":
		if err := run(ctx, "resize2fs", device); err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("grow ext filesystem: %v", err))
		}
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported filesystem %q", fsType)
	}
	return &csipb.NodeExpandVolumeResponse{}, nil
}

func (node *Node) mountedDevice(ctx context.Context, volumeID, volumePath string) (string, string, error) {
	node.mu.Lock()
	attached, found := node.connections[volumeID]
	node.mu.Unlock()
	if found && attached.device != "" {
		fsType, _ := mountFilesystem(ctx, volumePath)
		return attached.device, fsType, nil
	}
	output, err := commandOutput(ctx, "findmnt", "-n", "-o", "SOURCE,FSTYPE", "-T", volumePath)
	if err != nil {
		return "", "", fmt.Errorf("find mounted device for %s: %w", volumePath, err)
	}
	fields := strings.Fields(output)
	if len(fields) < 1 {
		return "", "", fmt.Errorf("no mounted device found for %s", volumePath)
	}
	fsType := node.FsType
	if len(fields) > 1 {
		fsType = fields[1]
	}
	return fields[0], fsType, nil
}

func mountFilesystem(ctx context.Context, path string) (string, error) {
	output, err := commandOutput(ctx, "findmnt", "-n", "-o", "FSTYPE", "-T", path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(output), nil
}

var mountInfoPath = "/proc/self/mountinfo"

// mountedPathsForDevice returns every mount point in this mount namespace whose
// backing source is the given block device. The node plugin mounts
// /var/lib/kubelet with bidirectional propagation, so host pod mounts are
// visible here even when the in-memory/state-file target list predates them.
func mountedPathsForDevice(device string) []string {
	if strings.TrimSpace(device) == "" {
		return nil
	}
	deviceInfo, deviceErr := os.Stat(device)
	data, err := os.ReadFile(mountInfoPath) //nolint:gosec // fixed proc path or test fixture
	if err != nil {
		return nil
	}
	seen := map[string]struct{}{}
	var paths []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		separator := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				separator = i
				break
			}
		}
		if separator < 0 || separator+2 >= len(fields) {
			continue
		}
		source := unescapeMountInfoField(fields[separator+2])
		matched := false
		if deviceErr == nil {
			if sourceInfo, err := os.Stat(source); err == nil { //nolint:gosec // source comes from the host mount table
				matched = os.SameFile(deviceInfo, sourceInfo)
			}
		}
		if !matched && filepath.Clean(source) != filepath.Clean(device) {
			continue
		}
		mountpoint := unescapeMountInfoField(fields[4])
		if _, exists := seen[mountpoint]; exists {
			continue
		}
		seen[mountpoint] = struct{}{}
		paths = append(paths, mountpoint)
	}
	sort.Strings(paths)
	return paths
}

func unescapeMountInfoField(value string) string {
	if !strings.Contains(value, `\`) {
		return value
	}
	var builder strings.Builder
	for index := 0; index < len(value); index++ {
		if value[index] == '\\' && index+3 < len(value) {
			if parsed, err := strconv.ParseUint(value[index+1:index+4], 8, 8); err == nil {
				builder.WriteByte(byte(parsed))
				index += 3
				continue
			}
		}
		builder.WriteByte(value[index])
	}
	return builder.String()
}

func (node *Node) rescanDevice(ctx context.Context, device string) error {
	name := filepath.Base(device)
	if strings.HasPrefix(name, "nvme") {
		// nvme1n1 -> nvme1: the namespace number is the suffix after the
		// controller name.
		index := strings.LastIndex(name, "n")
		if index <= 0 || index == len(name)-1 {
			return fmt.Errorf("cannot determine NVMe controller for %s", device)
		}
		return run(ctx, "nvme", "ns-rescan", "/dev/"+name[:index])
	}
	if strings.HasPrefix(name, "sd") {
		return run(ctx, "iscsiadm", "-m", "session", "--rescan")
	}
	// SCSI and virtio devices are refreshed by the normal block-device
	// reread path.
	return run(ctx, "blockdev", "--rereadpt", device)
}

func (node *Node) NodeGetVolumeStats(ctx context.Context, request *csipb.NodeGetVolumeStatsRequest) (*csipb.NodeGetVolumeStatsResponse, error) {
	if request.GetVolumePath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_path is required")
	}
	info, err := os.Stat(request.GetVolumePath())
	if err != nil {
		return &csipb.NodeGetVolumeStatsResponse{VolumeCondition: &csipb.VolumeCondition{
			Abnormal: true, Message: "volume path is not accessible",
		}}, nil
	}
	if !info.IsDir() {
		return &csipb.NodeGetVolumeStatsResponse{}, nil
	}
	mounted, mountErr := isMounted(ctx, request.GetVolumePath())
	if mountErr != nil {
		return &csipb.NodeGetVolumeStatsResponse{VolumeCondition: &csipb.VolumeCondition{
			Abnormal: true, Message: "volume mount state is unavailable",
		}}, nil
	}
	if !mounted {
		return &csipb.NodeGetVolumeStatsResponse{VolumeCondition: &csipb.VolumeCondition{
			Abnormal: true, Message: "volume is not mounted",
		}}, nil
	}
	if condition := volumeMountCondition(ctx, request.GetVolumePath()); condition != nil {
		return &csipb.NodeGetVolumeStatsResponse{VolumeCondition: condition}, nil
	}
	output, err := commandOutput(ctx, "stat", "-f", "-c", "%b %f %a %S", request.GetVolumePath())
	if err != nil {
		return &csipb.NodeGetVolumeStatsResponse{VolumeCondition: &csipb.VolumeCondition{
			Abnormal: true, Message: "filesystem statistics are unavailable",
		}}, nil
	}
	fields := strings.Fields(output)
	if len(fields) != 4 {
		return &csipb.NodeGetVolumeStatsResponse{VolumeCondition: &csipb.VolumeCondition{
			Abnormal: true, Message: "filesystem statistics are malformed",
		}}, nil
	}
	totalBlocks, _ := strconv.ParseInt(fields[0], 10, 64)
	availableBlocks, _ := strconv.ParseInt(fields[2], 10, 64)
	blockSize, _ := strconv.ParseInt(fields[3], 10, 64)
	total := totalBlocks * blockSize
	available := availableBlocks * blockSize
	return &csipb.NodeGetVolumeStatsResponse{
		Usage: []*csipb.VolumeUsage{{
			Total: total, Available: available, Used: total - available, Unit: csipb.VolumeUsage_BYTES,
		}},
		VolumeCondition: &csipb.VolumeCondition{Abnormal: false},
	}, nil
}

// volumeMountCondition reports an unhealthy mounted filesystem. A read-only
// mount is the visible symptom of an aborted ext4 journal after the target
// disappeared; external-health-monitor surfaces the condition as a pod event.
func volumeMountCondition(ctx context.Context, path string) *csipb.VolumeCondition {
	output, err := commandOutput(ctx, "findmnt", "-n", "-o", "SOURCE,OPTIONS", "-T", path)
	if err != nil {
		return &csipb.VolumeCondition{Abnormal: true, Message: "volume is not mounted"}
	}
	fields := strings.Fields(output)
	if len(fields) < 2 {
		return &csipb.VolumeCondition{Abnormal: true, Message: "volume mount information is incomplete"}
	}
	source, options := fields[0], fields[1]
	if strings.HasPrefix(source, "/dev/") {
		if _, err := os.Stat(source); err != nil {
			return &csipb.VolumeCondition{Abnormal: true, Message: "volume backing device is missing"}
		}
	}
	for _, option := range strings.Split(options, ",") {
		if strings.TrimSpace(option) == "ro" {
			return &csipb.VolumeCondition{Abnormal: true, Message: "filesystem is mounted read-only"}
		}
	}
	return nil
}

func (node *Node) connectISCSI(ctx context.Context, request *csipb.NodePublishVolumeRequest) (connection, error) {
	contextValues := request.GetPublishContext()
	target := contextValues["target"]
	portal := contextValues["portal"]
	lun := contextValues["lun"]
	initiator := contextValues["initiator"]
	if initiator == "" {
		initiator = node.Initiator
	}
	if target == "" || portal == "" {
		return connection{}, status.Error(codes.InvalidArgument, "publish_context target and portal are required")
	}
	if initiator == "" {
		return connection{}, status.Error(codes.InvalidArgument, "an iSCSI initiator name is required")
	}
	if err := writeInitiator(initiator); err != nil {
		return connection{}, status.Error(codes.Internal, err.Error())
	}
	base := []string{"-m", "node", "-T", target, "-p", portal}
	_ = run(ctx, "iscsiadm", append(base, "-o", "new")...)
	if username := contextValues["username"]; username != "" {
		credential, credentialErr := node.credential(ctx, contextValues)
		if credentialErr != nil {
			return connection{}, credentialErr
		}
		if err := run(ctx, "iscsiadm", append(base, "-o", "update", "-n", "node.session.auth.authmethod", "-v", "CHAP")...); err != nil {
			return connection{}, status.Error(codes.Internal, err.Error())
		}
		if err := run(ctx, "iscsiadm", append(base, "-o", "update", "-n", "node.session.auth.username", "-v", username)...); err != nil {
			return connection{}, status.Error(codes.Internal, err.Error())
		}
		if err := run(ctx, "iscsiadm", append(base, "-o", "update", "-n", "node.session.auth.password", "-v", credential)...); err != nil {
			return connection{}, status.Error(codes.Internal, err.Error())
		}
	}
	if loginErr := run(ctx, "iscsiadm", append(base, "--login")...); loginErr != nil {
		// A retried publish can find the session already established. Treat
		// that as success and continue with device discovery.
		if !iscsiSessionPresent(ctx, target) {
			return connection{}, status.Errorf(codes.Internal, "iSCSI login failed: %v", loginErr)
		}
	}
	device, err := waitForISCSIDevice(ctx, portal, target, lun)
	if err != nil {
		return connection{}, status.Error(codes.Internal, err.Error())
	}
	return connection{protocol: "iscsi", target: target, portal: portal, lun: lun, device: device}, nil
}

func iscsiSessionPresent(ctx context.Context, target string) bool {
	output, err := commandOutput(ctx, "iscsiadm", "-m", "session")
	return err == nil && strings.Contains(output, target)
}

// iscsiStartupManual reports whether the stored open-iscsi node record asks the
// operator, rather than iscsid, to bring this target up. The node plugin owns
// that login; automatic and onboot sessions are left to the initiator daemon.
func iscsiStartupManual(ctx context.Context, target, portal string) (bool, error) {
	output, err := commandOutput(ctx, "iscsiadm", "-m", "node", "-T", target, "-p", portal, "-o", "show")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "node.startup = manual" {
			return true, nil
		}
	}
	return false, nil
}

func (node *Node) connectNVMe(ctx context.Context, request *csipb.NodePublishVolumeRequest) (connection, error) {
	values := request.GetPublishContext()
	target := values["target"]
	portal := values["portal"]
	initiator := values["initiator"]
	credential := values["credential"]
	nsid := values["nsid"]
	if initiator == "" {
		initiator = node.Initiator
	}
	if nsid == "" {
		nsid = "1"
	}
	if target == "" || portal == "" {
		return connection{}, status.Error(codes.InvalidArgument, "publish_context target and portal are required for NVMe")
	}
	if initiator == "" {
		return connection{}, status.Error(codes.InvalidArgument, "an NVMe host NQN is required")
	}
	if credential == "" {
		var credentialErr error
		credential, credentialErr = node.credential(ctx, values)
		if credentialErr != nil {
			return connection{}, credentialErr
		}
	}
	host, port, err := net.SplitHostPort(portal)
	if err != nil {
		return connection{}, status.Errorf(codes.InvalidArgument, "invalid NVMe portal: %v", err)
	}
	if err := run(ctx, "nvme", "check-tls-key", "--insert",
		"--hostnqn", initiator, "--subsysnqn", target,
		"--keydata", credential, "--identity=1"); err != nil {
		return connection{}, status.Errorf(codes.Internal, "install NVMe TLS key: %v", err)
	}
	connectErr := run(ctx, "nvme", "connect", "-t", "tcp", "-a", host, "-s", port, "-n", target, "--hostnqn", initiator, "--tls")
	device, waitErr := waitForNVMeDevice(ctx, portal, target, nsid)
	if waitErr != nil {
		if connectErr != nil {
			return connection{}, status.Errorf(codes.Internal, "NVMe connect failed: %v", connectErr)
		}
		return connection{}, status.Error(codes.Internal, waitErr.Error())
	}
	return connection{protocol: "nvme-tcp", target: target, portal: portal, lun: nsid, device: device}, nil
}

func (node *Node) credential(ctx context.Context, values map[string]string) (string, error) {
	if credential := values["credential"]; credential != "" {
		return credential, nil
	}
	volumeID := values["volume_id"]
	if volumeID == "" {
		return "", status.Error(codes.InvalidArgument, "publish_context volume_id is required to fetch the credential")
	}
	endpoint := values["endpoint"]
	if endpoint == "" {
		endpoint = node.agentEndpoint
	}
	if endpoint == "" || node.agentTLS == nil {
		return "", status.Error(codes.FailedPrecondition, "node agent TLS client is not configured")
	}
	client := node.agent
	if client == nil || endpoint != node.agentEndpoint {
		dialed, err := dialHost(endpoint, node.agentTLS)
		if err != nil {
			return "", status.Errorf(codes.Unavailable, "dial agent %s: %v", endpoint, err)
		}
		defer func() { _ = dialed.close() }()
		client = dialed
	}
	response, err := client.volume.GetCredential(ctx, &koujav1.GetCredentialRequest{
		VolumeId: volumeID, Owner: values["owner"],
	})
	if err != nil {
		return "", status.Errorf(codes.FailedPrecondition, "fetch volume credential: %v", err)
	}
	if response.GetCredential() == "" {
		return "", status.Error(codes.FailedPrecondition, "agent returned an empty credential")
	}
	return response.GetCredential(), nil
}

func waitForNVMeDevice(ctx context.Context, portal, target, nsid string) (string, error) {
	candidates := []string{
		"/dev/disk/by-path/nvme-tcp-" + portal + "-nvme-" + target + "-ns-" + nsid,
		"/dev/disk/by-path/nvme-tcp-" + portal + "-nvme-" + target,
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		for _, candidate := range candidates {
			if _, err := os.Stat(candidate); err == nil {
				return candidate, nil
			}
		}
		if device := nvmeSysfsDevice(target, nsid); device != "" {
			return device, nil
		}
		if device := nvmeSubsysDevice(ctx, target, nsid); device != "" {
			return device, nil
		}
		if device := nvmeListItem(ctx, target); device != "" {
			return device, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("NVMe device did not appear for %s on %s", target, portal)
}

// nvmeSysfsDevice uses the controller's authoritative sysfs attributes rather
// than parsing nvme-cli output. The JSON list output changed across nvme-cli
// releases and does not always include the subsystem NQN.
func nvmeSysfsDevice(target, nsid string) string {
	entries, err := os.ReadDir("/sys/class/nvme")
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "nvme") {
			continue
		}
		subsysnqn, err := os.ReadFile("/sys/class/nvme/" + name + "/subsysnqn") //nolint:gosec // kernel-generated controller name
		if err != nil || strings.TrimSpace(string(subsysnqn)) != target {
			continue
		}
		device := "/dev/" + name + "n" + nsid
		if _, err := os.Stat(device); err == nil {
			return device
		}
	}
	return ""
}

func nvmeSubsysDevice(ctx context.Context, target, nsid string) string {
	output, err := commandOutput(ctx, "nvme", "list-subsys")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if !strings.Contains(line, target) {
			continue
		}
		matches := nvmeController.FindStringSubmatch(line)
		if len(matches) != 2 {
			continue
		}
		device := "/dev/" + matches[1] + "n" + nsid
		if _, err := os.Stat(device); err == nil {
			return device
		}
	}
	return ""
}

var nvmeController = regexp.MustCompile(`\bnvme\d+\b`)

// nvmeListOutput is used as a fallback on nvme-cli versions that expose the
// namespace path in JSON rather than in list-subsys text.
type nvmeListOutput struct {
	Devices []struct {
		DevicePath   string `json:"DevicePath"`
		SubsystemNQN string `json:"SubsystemNQN"`
	} `json:"Devices"`
}

func nvmeListItem(ctx context.Context, target string) string {
	output, err := commandOutput(ctx, "nvme", "list", "-o", "json")
	if err != nil {
		return ""
	}
	var list nvmeListOutput
	if json.Unmarshal([]byte(output), &list) != nil {
		return ""
	}
	for _, device := range list.Devices {
		if device.SubsystemNQN == target {
			return device.DevicePath
		}
	}
	return ""
}

var iscsiInitiatorPath = "/etc/iscsi/initiatorname.iscsi"

func writeInitiator(value string) error {
	path := iscsiInitiatorPath
	if err := os.MkdirAll("/etc/iscsi", 0o750); err != nil {
		return fmt.Errorf("create /etc/iscsi: %w", err)
	}
	return os.WriteFile(path, []byte("InitiatorName="+value+"\n"), 0o600) //nolint:gosec // target path is fixed
}

func ensureFilesystem(ctx context.Context, device, fsType string) error {
	output, err := commandOutput(ctx, "blkid", "-o", "value", "-s", "TYPE", device)
	if err == nil && strings.TrimSpace(output) != "" {
		return nil
	}
	switch fsType {
	case "ext4", "xfs":
		return run(ctx, "mkfs."+fsType, "-F", device)
	default:
		return fmt.Errorf("unsupported filesystem %q", fsType)
	}
}

var attachedDisk = regexp.MustCompile(`Attached scsi disk\s+(\S+)`)

// iscsiAttachedDevice returns the SCSI disk that the session output associates
// with target. `iscsiadm -m session -P 3` lists every target on the host, so
// the search must stay inside the requested target's section: taking the first
// attached disk globally returns another volume's block device when several
// volumes are logged in on the same node.
func iscsiAttachedDevice(output, target, lun string) string {
	inTarget := false
	targetLUN := ""
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "Target: ") {
			fields := strings.Fields(line)
			inTarget = len(fields) >= 2 && fields[1] == target
			targetLUN = ""
			continue
		}
		if !inTarget {
			continue
		}
		if index := strings.Index(line, "Lun: "); index >= 0 {
			if fields := strings.Fields(line[index+len("Lun: "):]); len(fields) > 0 {
				targetLUN = fields[0]
			}
			continue
		}
		matches := attachedDisk.FindStringSubmatch(line)
		if len(matches) != 2 {
			continue
		}
		if lun == "" || targetLUN == "" || targetLUN == lun {
			return matches[1]
		}
	}
	return ""
}

// ensureDeviceNode makes new block devices visible inside kind's /dev tmpfs.
// On a normal host the node already exists and this is a no-op.
func ensureDeviceNode(name string) error {
	path := "/dev/" + name
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	value, err := os.ReadFile("/sys/block/" + name + "/dev") //nolint:gosec // kernel-generated device name
	if err != nil {
		return err
	}
	var major, minor uint32
	if _, err := fmt.Sscanf(strings.TrimSpace(string(value)), "%d:%d", &major, &minor); err != nil {
		return fmt.Errorf("parse device number for %s: %w", name, err)
	}
	//nolint:gosec // Linux dev_t is represented in an int
	if err := unix.Mknod(path, unix.S_IFBLK|0o600, int(unix.Mkdev(major, minor))); err != nil {
		return fmt.Errorf("create device node %s: %w", path, err)
	}
	return nil
}

func waitForISCSIDevice(ctx context.Context, portal, target, lun string) (string, error) {
	byPath := "/dev/disk/by-path/ip-" + portal + "-iscsi-" + target + "-lun-" + lun
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(byPath); err == nil {
			return byPath, nil
		}
		// The by-path symlink can lag the login until udev processes the new
		// SCSI device. Fall back to the session output, but only to a disk
		// listed under this target; anything else may belong to another
		// volume that is logged in on the same node.
		if output, err := commandOutput(ctx, "iscsiadm", "-m", "session", "-P", "3"); err == nil {
			if name := iscsiAttachedDevice(output, target, lun); name != "" {
				if err := ensureDeviceNode(name); err == nil {
					return "/dev/" + name, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("iSCSI device did not appear for %s on %s", target, portal)
}

func isMounted(ctx context.Context, target string) (bool, error) {
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	command := exec.CommandContext(ctx, "mountpoint", "-q", target) //nolint:gosec // fixed command and validated path
	err := command.Run()
	if err == nil {
		return true, nil
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		return false, nil
	}
	return false, err
}

func run(ctx context.Context, command string, args ...string) error {
	cmd := exec.CommandContext(ctx, command, args...) //nolint:gosec // fixed command names and explicit argv
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", command, err, strings.TrimSpace(string(output)))
	}
	return nil
}

func commandOutput(ctx context.Context, command string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, command, args...) //nolint:gosec // fixed command names and explicit argv
	output, err := cmd.CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("%s: %w: %s", command, err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}
