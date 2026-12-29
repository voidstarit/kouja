package csi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	koujav1 "github.com/voidstarit/kouja/gen/kouja/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// ClusterSnapshot captures the PersistentVolumeClaims that currently exist in
// the cluster. A kouja volume is kept whenever its PV points to an existing
// PVC, regardless of node readiness, pod health, attachment state, or PV
// reclaim policy. InUseHandles is the direct PV-to-PVC match; LivePVCUIDs
// gives the cleanup pass a second check through placement records when a PV
// object is temporarily missing.
type ClusterSnapshot struct {
	InUseHandles map[string]struct{}
	LivePVCUIDs  map[string]struct{}
}

// ClusterInventory builds a snapshot of the Kubernetes references that protect
// kouja volumes from orphan cleanup.
type ClusterInventory interface {
	Snapshot(ctx context.Context) (ClusterSnapshot, error)
}

// CleanupReport summarizes one orphan cleanup pass.
type CleanupReport struct {
	VolumesDeleted    int
	PlacementsDeleted int
	VolumesSkipped    int
	PlacementsSkipped int
}

type claimKey struct {
	namespace string
	name      string
}

// Snapshot implements ClusterInventory for the in-cluster Kubernetes API.
// Only persistent volume claims are authoritative for volume liveness: a
// down node or crashed pod still has its PVC object, so its volume is kept
// until the PVC itself is gone.
func (lookup *KubernetesAttachmentLookup) Snapshot(ctx context.Context) (ClusterSnapshot, error) {
	snapshot := ClusterSnapshot{
		InUseHandles: map[string]struct{}{},
		LivePVCUIDs:  map[string]struct{}{},
	}
	persistentVolumes, err := lookup.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return snapshot, fmt.Errorf("csi: list persistent volumes for cleanup: %w", err)
	}
	claims, err := lookup.client.CoreV1().PersistentVolumeClaims(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return snapshot, fmt.Errorf("csi: list persistent volume claims for cleanup: %w", err)
	}

	claimsByKey := make(map[claimKey]types.UID, len(claims.Items))
	for index := range claims.Items {
		pvc := &claims.Items[index]
		claimsByKey[claimKey{namespace: pvc.Namespace, name: pvc.Name}] = pvc.UID
		if pvc.UID != "" {
			snapshot.LivePVCUIDs[string(pvc.UID)] = struct{}{}
		}
	}

	for index := range persistentVolumes.Items {
		pv := &persistentVolumes.Items[index]
		if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != DriverName {
			continue
		}
		handle := pv.Spec.CSI.VolumeHandle
		if handle == "" || pv.Spec.ClaimRef == nil {
			continue
		}
		ref := pv.Spec.ClaimRef
		uid, exists := claimsByKey[claimKey{namespace: ref.Namespace, name: ref.Name}]
		if exists && (ref.UID == "" || uid == ref.UID) {
			snapshot.InUseHandles[handle] = struct{}{}
		}
	}
	return snapshot, nil
}

func placementMatchesLivePVC(record PlacementRecord, liveUIDs map[string]struct{}) bool {
	if len(liveUIDs) == 0 {
		return false
	}
	name := record.CSIVolumeName
	if name == "" {
		name = record.Key
	}
	if name == "" {
		return false
	}
	for uid := range liveUIDs {
		if uid != "" && strings.Contains(name, uid) {
			return true
		}
	}
	return false
}

// RunCleanup scans for orphaned kouja volumes and placement records at startup
// and then every interval. A non-positive interval disables the loop.
func (controller *Controller) RunCleanup(ctx context.Context, interval, grace time.Duration) {
	if interval <= 0 {
		return
	}
	if grace < 0 {
		grace = 0
	}
	controller.cleanupAndLog(ctx, grace)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			controller.cleanupAndLog(ctx, grace)
		}
	}
}

func (controller *Controller) cleanupAndLog(ctx context.Context, grace time.Duration) {
	report, err := controller.CleanupOnce(ctx, grace)
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("CSI orphan cleanup failed", "error", err)
		return
	}
	if report.VolumesDeleted > 0 || report.PlacementsDeleted > 0 {
		slog.Info("CSI orphan cleanup released unused resources",
			"volumes_deleted", report.VolumesDeleted,
			"placements_deleted", report.PlacementsDeleted,
			"volumes_skipped", report.VolumesSkipped,
			"placements_skipped", report.PlacementsSkipped)
	}
}

// CleanupOnce removes kouja volumes owned by this controller client that no
// longer have a corresponding PersistentVolumeClaim, then deletes leftover
// placement records. Node health, pod state, and VolumeAttachment presence are
// deliberately not used to decide that a volume is gone: while the PVC exists,
// the volume stays reserved. Volumes are force-deleted after a grace period so
// a stale iSCSI/NVMe session cannot keep unreferenced storage reserved.
// Placement records are deleted only after the corresponding host was scanned
// and no backing volume remains.
func (controller *Controller) CleanupOnce(ctx context.Context, grace time.Duration) (CleanupReport, error) {
	report := CleanupReport{}
	if controller.inventory == nil {
		return report, errors.New("csi: cleanup inventory is not configured")
	}
	if grace < 0 {
		grace = 0
	}
	snapshot, err := controller.inventory.Snapshot(ctx)
	if err != nil {
		return report, err
	}
	if snapshot.InUseHandles == nil {
		snapshot.InUseHandles = map[string]struct{}{}
	}
	if snapshot.LivePVCUIDs == nil {
		snapshot.LivePVCUIDs = map[string]struct{}{}
	}

	var (
		errs       []error
		placements []PlacementRecord
		byResource = map[string]PlacementRecord{}
		byVolumeID = map[string]PlacementRecord{}
	)
	if controller.placement != nil {
		records, listErr := controller.placement.List(ctx)
		if listErr != nil {
			errs = append(errs, fmt.Errorf("csi: list placements for cleanup: %w", listErr))
		} else {
			placements = records
			sort.Slice(placements, func(i, j int) bool { return placements[i].Key < placements[j].Key })
			for _, record := range placements {
				if record.ResourceUUID != "" {
					byResource[placementResourceKey(record.HostUUID, record.ResourceUUID)] = record
				}
				if record.VolumeID != "" {
					byVolumeID[placementVolumeKey(record.HostUUID, record.VolumeID)] = record
				}
			}
		}
	}

	controller.mu.RLock()
	hosts := append([]*hostClient(nil), controller.hosts...)
	controller.mu.RUnlock()

	type hostScan struct {
		ok         bool
		byResource map[string]*koujav1.Volume
		byVolumeID map[string]*koujav1.Volume
	}
	scans := make(map[string]*hostScan, len(hosts))
	for _, host := range hosts {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			return report, errors.Join(errs...)
		}
		info, infoErr := host.volume.GetInfo(ctx, &koujav1.GetInfoRequest{})
		if infoErr != nil {
			errs = append(errs, fmt.Errorf("csi: read host info for cleanup: %w", infoErr))
			continue
		}
		hostUUID := info.GetHostUuid()
		if hostUUID == "" {
			hostUUID = host.uuid
		}
		if hostUUID == "" {
			errs = append(errs, errors.New("csi: host UUID is unavailable for cleanup"))
			continue
		}
		callerOwner := info.GetCallerOwner()
		if callerOwner == "" {
			// Without a caller owner we cannot prove which volumes belong to
			// this controller, so never delete anything on this host.
			errs = append(errs, fmt.Errorf("csi: caller owner is unavailable for cleanup on host %s", hostUUID))
			scans[hostUUID] = &hostScan{}
			continue
		}
		volumes, listErr := listHostMyVolumes(ctx, host)
		if listErr != nil {
			scans[hostUUID] = &hostScan{}
			errs = append(errs, fmt.Errorf("csi: list volumes on host %s for cleanup: %w", hostUUID, listErr))
			continue
		}
		scan := &hostScan{
			ok:         true,
			byResource: make(map[string]*koujav1.Volume, len(volumes)),
			byVolumeID: make(map[string]*koujav1.Volume, len(volumes)),
		}
		for _, volume := range volumes {
			scan.byResource[volume.GetResourceUuid()] = volume
			scan.byVolumeID[volume.GetVolumeId()] = volume
		}
		scans[hostUUID] = scan
		for _, volume := range volumes {
			if volume.GetOwner() != callerOwner {
				// Volumes owned by another kouja client are out of scope even
				// if a host or older agent returns them from ListVolumes or
				// ListMyVolumes.
				continue
			}
			handle := FormatVolumeHandle(hostUUID, volume.GetResourceUuid())
			if _, inUse := snapshot.InUseHandles[handle]; inUse {
				continue
			}
			if record, ok := byResource[placementResourceKey(hostUUID, volume.GetResourceUuid())]; ok &&
				placementMatchesLivePVC(record, snapshot.LivePVCUIDs) {
				continue
			}
			if record, ok := byVolumeID[placementVolumeKey(hostUUID, volume.GetVolumeId())]; ok &&
				placementMatchesLivePVC(record, snapshot.LivePVCUIDs) {
				continue
			}
			if !controller.orphanEligible(volume, hostUUID, grace, byResource, byVolumeID) {
				report.VolumesSkipped++
				continue
			}
			_, deleteErr := host.volume.DeleteVolume(ctx, &koujav1.DeleteVolumeRequest{
				VolumeId: volume.GetVolumeId(), Force: true,
			})
			if deleteErr != nil && status.Code(deleteErr) != codes.NotFound {
				errs = append(errs, fmt.Errorf("csi: delete orphan volume %s on host %s: %w",
					volume.GetVolumeId(), hostUUID, deleteErr))
				continue
			}
			delete(scan.byResource, volume.GetResourceUuid())
			delete(scan.byVolumeID, volume.GetVolumeId())
			report.VolumesDeleted++
		}
	}

	if controller.placement != nil {
		for _, record := range placements {
			if placementMatchesLivePVC(record, snapshot.LivePVCUIDs) {
				continue
			}
			if record.ResourceUUID != "" {
				handle := FormatVolumeHandle(record.HostUUID, record.ResourceUUID)
				if _, inUse := snapshot.InUseHandles[handle]; inUse {
					continue
				}
			}
			if !placementEligible(record, grace, controller.currentTime()) {
				report.PlacementsSkipped++
				continue
			}
			if record.HostUUID == "" {
				if deleteErr := controller.placement.Delete(ctx, record.Key); deleteErr != nil {
					errs = append(errs, fmt.Errorf("csi: delete placement %s: %w", record.Key, deleteErr))
					continue
				}
				report.PlacementsDeleted++
				continue
			}
			scan, configured := scans[record.HostUUID]
			if !configured || !scan.ok {
				// The backing host was not reachable or is not configured.
				// Keep the record until the volume's absence can be confirmed.
				report.PlacementsSkipped++
				continue
			}
			var volume *koujav1.Volume
			switch {
			case record.ResourceUUID != "":
				volume = scan.byResource[record.ResourceUUID]
			case record.VolumeID != "":
				volume = scan.byVolumeID[record.VolumeID]
			}
			if volume != nil {
				handle := FormatVolumeHandle(record.HostUUID, volume.GetResourceUuid())
				if _, inUse := snapshot.InUseHandles[handle]; inUse {
					continue
				}
				// The volume still exists and its deletion failed or is still
				// inside the grace period. Keep the record for the next pass.
				report.PlacementsSkipped++
				continue
			}
			if deleteErr := controller.placement.Delete(ctx, record.Key); deleteErr != nil {
				errs = append(errs, fmt.Errorf("csi: delete placement %s: %w", record.Key, deleteErr))
				continue
			}
			report.PlacementsDeleted++
		}
	}
	if ctx.Err() != nil {
		errs = append(errs, ctx.Err())
	}
	return report, errors.Join(errs...)
}

func (controller *Controller) currentTime() time.Time {
	if controller.now != nil {
		return controller.now().UTC()
	}
	return time.Now().UTC()
}

func (controller *Controller) orphanEligible(volume *koujav1.Volume, hostUUID string, grace time.Duration, byResource, byVolumeID map[string]PlacementRecord) bool {
	if grace <= 0 {
		return true
	}
	newest := latestTime(volume.GetCreatedAt().AsTime(), volume.GetUpdatedAt().AsTime())
	if record, ok := byResource[placementResourceKey(hostUUID, volume.GetResourceUuid())]; ok {
		newest = latestTime(newest, record.UpdatedAt, record.CreatedAt)
	}
	if record, ok := byVolumeID[placementVolumeKey(hostUUID, volume.GetVolumeId())]; ok {
		newest = latestTime(newest, record.UpdatedAt, record.CreatedAt)
	}
	if newest.IsZero() {
		return true
	}
	return !newest.After(controller.currentTime().Add(-grace))
}

func placementEligible(record PlacementRecord, grace time.Duration, now time.Time) bool {
	if grace <= 0 {
		return true
	}
	newest := latestTime(record.UpdatedAt, record.CreatedAt)
	if newest.IsZero() {
		return true
	}
	return !newest.After(now.Add(-grace))
}

func latestTime(values ...time.Time) time.Time {
	latest := time.Time{}
	for _, value := range values {
		if !value.IsZero() && value.After(latest) {
			latest = value
		}
	}
	return latest
}

func placementResourceKey(hostUUID, resourceUUID string) string {
	return hostUUID + "\x00" + resourceUUID
}

func placementVolumeKey(hostUUID, volumeID string) string {
	return hostUUID + "\x00" + volumeID
}
