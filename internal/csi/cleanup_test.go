package csi

import (
	"context"
	"errors"
	"testing"
	"time"

	koujav1 "github.com/voidstarit/kouja/gen/kouja/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

type fakeClusterInventory struct {
	snapshot ClusterSnapshot
	err      error
}

func (inventory fakeClusterInventory) Snapshot(context.Context) (ClusterSnapshot, error) {
	if inventory.err != nil {
		return ClusterSnapshot{}, inventory.err
	}
	return inventory.snapshot, nil
}

func bddTestOrphanCleanup(t testing.TB) {
	const owner = "spiffe://kouja/controller/test"
	const otherOwner = "spiffe://kouja/caller/other"
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-time.Hour)
	freshTime := now.Add(-time.Minute)
	oldProto := timestamppb.New(oldTime)
	freshProto := timestamppb.New(freshTime)

	controller, volume, _, _, placement := newTestController()
	controller.now = func() time.Time { return now }
	controller.inventory = fakeClusterInventory{snapshot: ClusterSnapshot{
		InUseHandles: map[string]struct{}{
			"v1:host-1:resource-keep": {},
		},
		LivePVCUIDs: map[string]struct{}{
			"pvc-uid-live": {},
		},
	}}
	volume.volumes = []*koujav1.Volume{
		{Owner: owner, VolumeId: "vol-old", ResourceUuid: "resource-old", CreatedAt: oldProto, UpdatedAt: oldProto},
		{Owner: owner, VolumeId: "vol-fresh", ResourceUuid: "resource-fresh", CreatedAt: freshProto, UpdatedAt: freshProto},
		{Owner: owner, VolumeId: "vol-keep", ResourceUuid: "resource-keep", CreatedAt: oldProto, UpdatedAt: oldProto},
		{Owner: owner, VolumeId: "vol-pvc-only", ResourceUuid: "resource-pvc-only", CreatedAt: oldProto, UpdatedAt: oldProto},
		{Owner: otherOwner, VolumeId: "vol-other-client", ResourceUuid: "resource-other-client", CreatedAt: oldProto, UpdatedAt: oldProto},
	}
	placement.records = map[string]PlacementRecord{
		"p-old": {
			Key: "p-old", HostUUID: "host-1", VolumeID: "vol-old",
			ResourceUUID: "resource-old", UpdatedAt: oldTime,
		},
		"p-left": {
			Key: "p-left", HostUUID: "host-1", VolumeID: "vol-gone", UpdatedAt: oldTime,
		},
		"p-keep": {
			Key: "p-keep", HostUUID: "host-1", VolumeID: "vol-keep",
			ResourceUUID: "resource-keep", UpdatedAt: oldTime,
		},
		"p-fresh": {
			Key: "p-fresh", HostUUID: "host-1", VolumeID: "vol-fresh",
			ResourceUUID: "resource-fresh", UpdatedAt: freshTime,
		},
		"p-other-host": {
			Key: "p-other-host", HostUUID: "host-2", VolumeID: "vol-other", UpdatedAt: oldTime,
		},
		"pvc-pvc-uid-live": {
			Key: "pvc-pvc-uid-live", CSIVolumeName: "pvc-pvc-uid-live",
			HostUUID: "host-1", VolumeID: "vol-pvc-only",
			ResourceUUID: "resource-pvc-only", UpdatedAt: oldTime,
		},
	}

	report, err := controller.CleanupOnce(context.Background(), 10*time.Minute)
	if err != nil {
		t.Fatalf("CleanupOnce: %v", err)
	}
	if report.VolumesDeleted != 1 || report.PlacementsDeleted != 2 {
		t.Fatalf("report = %#v", report)
	}
	if len(volume.deleteRequests) != 1 {
		t.Fatalf("delete requests = %#v", volume.deleteRequests)
	}
	deleted := volume.deleteRequests[0]
	if deleted.GetVolumeId() != "vol-old" || !deleted.GetForce() {
		t.Fatalf("orphan delete request = %#v", deleted)
	}
	for _, key := range []string{"p-old", "p-left"} {
		if _, exists := placement.records[key]; exists {
			t.Fatalf("placement %s was not deleted: %#v", key, placement.records)
		}
	}
	for _, key := range []string{"p-keep", "p-fresh", "p-other-host", "pvc-pvc-uid-live"} {
		if _, exists := placement.records[key]; !exists {
			t.Fatalf("placement %s was deleted: %#v", key, placement.records)
		}
	}

	// A failed delete retries on the next scan and keeps the placement record
	// until the backing volume is actually gone.
	controller2, volume2, _, _, placement2 := newTestController()
	controller2.now = func() time.Time { return now }
	controller2.inventory = fakeClusterInventory{}
	volume2.volumes = []*koujav1.Volume{{
		Owner: owner, VolumeId: "vol-fail", ResourceUuid: "resource-fail", CreatedAt: oldProto, UpdatedAt: oldProto,
	}}
	placement2.records = map[string]PlacementRecord{
		"p-fail": {
			Key: "p-fail", HostUUID: "host-1", VolumeID: "vol-fail",
			ResourceUUID: "resource-fail", UpdatedAt: oldTime,
		},
	}
	volume2.deleteErr = errors.New("agent unavailable")
	if _, err := controller2.CleanupOnce(context.Background(), 10*time.Minute); err == nil {
		t.Fatal("failed orphan cleanup did not report an error")
	}
	if _, exists := placement2.records["p-fail"]; !exists {
		t.Fatalf("failed cleanup deleted placement: %#v", placement2.records)
	}
	volume2.deleteErr = nil
	report, err = controller2.CleanupOnce(context.Background(), 10*time.Minute)
	if err != nil {
		t.Fatalf("retry CleanupOnce: %v", err)
	}
	if report.VolumesDeleted != 1 || report.PlacementsDeleted != 1 {
		t.Fatalf("retry report = %#v", report)
	}
	if _, exists := placement2.records["p-fail"]; exists {
		t.Fatalf("retry did not delete placement: %#v", placement2.records)
	}

	// An inventory failure must not release any storage.
	controller3, volume3, _, _, placement3 := newTestController()
	controller3.now = func() time.Time { return now }
	controller3.inventory = fakeClusterInventory{err: errors.New("API down")}
	volume3.volumes = []*koujav1.Volume{{
		Owner: owner, VolumeId: "vol-old", ResourceUuid: "resource-old", CreatedAt: oldProto, UpdatedAt: oldProto,
	}}
	placement3.records = map[string]PlacementRecord{
		"p-old": {Key: "p-old", HostUUID: "host-1", VolumeID: "vol-old", ResourceUUID: "resource-old", UpdatedAt: oldTime},
	}
	if _, err := controller3.CleanupOnce(context.Background(), 10*time.Minute); err == nil {
		t.Fatal("inventory failure did not fail cleanup")
	}
	if len(volume3.deleteRequests) != 0 || len(placement3.records) != 1 {
		t.Fatalf("inventory failure changed state: deletes=%#v placements=%#v", volume3.deleteRequests, placement3.records)
	}

	controller4, _, _, _, _ := newTestController()
	controller4.inventory = nil
	if _, err := controller4.CleanupOnce(context.Background(), 0); err == nil {
		t.Fatal("missing inventory did not fail cleanup")
	}

	// Missing caller identity must leave storage untouched.
	controller5, volume5, _, _, _ := newTestController()
	volume5.info = &koujav1.GetInfoResponse{
		HostUuid: "host-1", Ready: true,
		Protocols: []koujav1.Protocol{koujav1.Protocol_PROTOCOL_ISCSI},
	}
	controller5.inventory = fakeClusterInventory{}
	volume5.volumes = []*koujav1.Volume{{
		Owner: owner, VolumeId: "vol-old", ResourceUuid: "resource-old", CreatedAt: oldProto, UpdatedAt: oldProto,
	}}
	if _, err := controller5.CleanupOnce(context.Background(), 0); err == nil {
		t.Fatal("missing caller owner did not fail cleanup")
	}
	if len(volume5.deleteRequests) != 0 {
		t.Fatalf("missing caller owner deleted volume: %#v", volume5.deleteRequests)
	}
}

func bddTestKubernetesCleanupSnapshot(t testing.TB) {
	now := time.Now().UTC()
	pvc := func(namespace, name string, uid types.UID) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name, UID: uid,
		}}
	}
	pv := func(name, handle, driver string, reclaim corev1.PersistentVolumeReclaimPolicy, ref *corev1.ObjectReference) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeReclaimPolicy: reclaim,
				PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
					Driver: driver, VolumeHandle: handle,
				}},
				ClaimRef: ref,
			},
		}
	}
	ref := func(namespace, name string, uid types.UID) *corev1.ObjectReference {
		return &corev1.ObjectReference{Namespace: namespace, Name: name, UID: uid}
	}
	deletingAt := metav1.NewTime(now)
	deletingPVC := pvc("ns", "pvc-deleting", "uid-deleting")
	deletingPVC.DeletionTimestamp = &deletingAt
	attachedPVName := "pv-attached"
	objects := []any{
		pvc("ns", "pvc-live", "uid-live"),
		deletingPVC,
		pv("pv-live", "v1:host-1:live", DriverName, corev1.PersistentVolumeReclaimDelete, ref("ns", "pvc-live", "uid-live")),
		pv("pv-deleting-pvc", "v1:host-1:deleting", DriverName, corev1.PersistentVolumeReclaimDelete, ref("ns", "pvc-deleting", "uid-deleting")),
		pv("pv-retain", "v1:host-1:retain", DriverName, corev1.PersistentVolumeReclaimRetain, ref("ns", "pvc-gone", "uid-gone")),
		pv("pv-delete", "v1:host-1:delete", DriverName, corev1.PersistentVolumeReclaimDelete, ref("ns", "pvc-gone", "uid-gone")),
		pv("pv-static", "v1:host-1:static", DriverName, corev1.PersistentVolumeReclaimDelete, nil),
		pv("pv-attached", "v1:host-1:attached", DriverName, corev1.PersistentVolumeReclaimDelete, ref("ns", "pvc-gone", "uid-gone")),
		pv("pv-pod", "v1:host-1:pod", DriverName, corev1.PersistentVolumeReclaimDelete, ref("ns", "pvc-missing", "uid-missing")),
		pv("pv-wrong-driver", "v1:host-1:wrong", "other.csi.example", corev1.PersistentVolumeReclaimDelete, ref("ns", "pvc-gone", "uid-gone")),
		pvc("ns", "pvc-recreated", "uid-new"),
		pv("pv-remount", "v1:host-1:remount", DriverName, corev1.PersistentVolumeReclaimDelete, ref("ns", "pvc-recreated", "uid-old")),
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pod-1"},
			Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
				Name: "data",
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: "pvc-missing",
				}},
			}}},
		},
		&storagev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "va-live"},
			Spec: storagev1.VolumeAttachmentSpec{Source: storagev1.VolumeAttachmentSource{
				PersistentVolumeName: &attachedPVName,
			}},
		},
	}
	clientset := fake.NewSimpleClientset()
	ctx := context.Background()
	for _, object := range objects {
		switch value := object.(type) {
		case *corev1.PersistentVolume:
			if _, err := clientset.CoreV1().PersistentVolumes().Create(ctx, value, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		case *corev1.PersistentVolumeClaim:
			if _, err := clientset.CoreV1().PersistentVolumeClaims(value.Namespace).Create(ctx, value, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		case *corev1.Pod:
			if _, err := clientset.CoreV1().Pods(value.Namespace).Create(ctx, value, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		case *storagev1.VolumeAttachment:
			if _, err := clientset.StorageV1().VolumeAttachments().Create(ctx, value, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	lookup := &KubernetesAttachmentLookup{client: clientset}
	snapshot, err := lookup.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	wantInUse := []string{"v1:host-1:live", "v1:host-1:deleting"}
	if len(snapshot.InUseHandles) != len(wantInUse) {
		t.Fatalf("in-use handles = %#v", snapshot.InUseHandles)
	}
	for _, handle := range wantInUse {
		if _, ok := snapshot.InUseHandles[handle]; !ok {
			t.Fatalf("handle %s missing from in-use set %#v", handle, snapshot.InUseHandles)
		}
	}
	for _, handle := range []string{
		"v1:host-1:retain", "v1:host-1:delete", "v1:host-1:static",
		"v1:host-1:attached", "v1:host-1:pod", "v1:host-1:wrong", "v1:host-1:remount",
	} {
		if _, ok := snapshot.InUseHandles[handle]; ok {
			t.Fatalf("handle %s should not be in use: %#v", handle, snapshot.InUseHandles)
		}
	}
	for _, uid := range []string{"uid-live", "uid-deleting", "uid-new"} {
		if _, ok := snapshot.LivePVCUIDs[uid]; !ok {
			t.Fatalf("PVC UID %s missing from live set %#v", uid, snapshot.LivePVCUIDs)
		}
	}
	if _, ok := snapshot.LivePVCUIDs["uid-gone"]; ok {
		t.Fatalf("deleted PVC UID is live: %#v", snapshot.LivePVCUIDs)
	}
}
