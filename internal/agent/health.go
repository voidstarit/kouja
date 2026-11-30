package agent

import (
	"fmt"
	"sync"
	"time"

	"github.com/voidstarit/kouja/internal/observability"
)

// HealthSnapshot is the readiness view exposed by /readyz. Ready is false
// while startup reconciliation runs and when the database expects exports but
// no live target exists. Degraded is true when volumes are in drift or some
// expected exports have no live target, but the host can still serve the rest.
type HealthSnapshot struct {
	Ready           bool      `json:"ready"`
	StartupComplete bool      `json:"startup_complete"`
	Volumes         int       `json:"volumes"`
	Exports         int       `json:"exports"`
	Targets         int       `json:"targets"`
	DriftVolumes    int       `json:"drift_volumes"`
	Degraded        bool      `json:"degraded"`
	Reason          string    `json:"reason,omitempty"`
	ObservedAt      time.Time `json:"observed_at"`
}

// HealthMonitor keeps the most recent reconciliation snapshot. The reconciler
// writes counts; /readyz and GetInfo read them without touching configfs.
type HealthMonitor struct {
	mu           sync.RWMutex
	startupReady bool
	snapshot     HealthSnapshot
	metrics      *observability.Metrics
	observer     func(HealthSnapshot)
}

func NewHealthMonitor(metrics ...*observability.Metrics) *HealthMonitor {
	monitor := &HealthMonitor{snapshot: HealthSnapshot{ObservedAt: time.Now().UTC()}}
	if len(metrics) > 0 {
		monitor.metrics = metrics[0]
	}
	monitor.updateMetrics()
	return monitor
}

// SetStartupReady records whether the startup restore and reconciliation have
// completed. Readiness remains false when the snapshot expects exports but
// observes no live targets, even after startup.
func (monitor *HealthMonitor) SetStartupReady(ready bool) {
	if monitor == nil {
		return
	}
	monitor.mu.Lock()
	monitor.startupReady = ready
	monitor.mu.Unlock()
	monitor.notify()
}

func (monitor *HealthMonitor) Update(snapshot HealthSnapshot) {
	if monitor == nil {
		return
	}
	monitor.mu.Lock()
	monitor.snapshot = snapshot
	monitor.mu.Unlock()
	monitor.notify()
}

// SetObserver installs a callback for readiness changes. The callback is
// invoked immediately with the current snapshot and then after every update.
func (monitor *HealthMonitor) SetObserver(observer func(HealthSnapshot)) {
	if monitor == nil {
		return
	}
	monitor.mu.Lock()
	monitor.observer = observer
	monitor.mu.Unlock()
	if observer != nil {
		observer(monitor.Snapshot())
	}
}

func (monitor *HealthMonitor) Snapshot() HealthSnapshot {
	if monitor == nil {
		return HealthSnapshot{Reason: "health monitor unavailable"}
	}
	monitor.mu.RLock()
	snapshot := monitor.snapshot
	startupReady := monitor.startupReady
	monitor.mu.RUnlock()
	return evaluateHealth(snapshot, startupReady)
}

func (monitor *HealthMonitor) Ready() bool {
	return monitor.Snapshot().Ready
}

// StartupComplete reports whether startup restore and reconciliation finished.
// Mutations are gated on this, not on live-target health: an operator must be
// able to repair a host that is up but not serving targets.
func (monitor *HealthMonitor) StartupComplete() bool {
	if monitor == nil {
		return false
	}
	monitor.mu.RLock()
	defer monitor.mu.RUnlock()
	return monitor.startupReady
}

func evaluateHealth(snapshot HealthSnapshot, startupReady bool) HealthSnapshot {
	snapshot.StartupComplete = startupReady
	snapshot.Ready = false
	switch {
	case !startupReady:
		snapshot.Reason = "startup reconciliation in progress"
	case snapshot.Exports > 0 && snapshot.Targets == 0:
		snapshot.Reason = "no live targets for exported volumes"
	default:
		snapshot.Ready = true
	}
	if snapshot.DriftVolumes > 0 {
		snapshot.Degraded = true
		if snapshot.Reason == "" {
			snapshot.Reason = fmt.Sprintf("%d volumes in drift", snapshot.DriftVolumes)
		}
	}
	if snapshot.Ready && snapshot.Targets < snapshot.Exports {
		snapshot.Degraded = true
		if snapshot.Reason == "" {
			snapshot.Reason = "some exported volumes have no live target"
		}
	}
	return snapshot
}

func (monitor *HealthMonitor) notify() {
	if monitor == nil {
		return
	}
	monitor.updateMetrics()
	monitor.mu.RLock()
	observer := monitor.observer
	monitor.mu.RUnlock()
	if observer != nil {
		observer(monitor.Snapshot())
	}
}

func (monitor *HealthMonitor) updateMetrics() {
	if monitor == nil || monitor.metrics == nil {
		return
	}
	snapshot := monitor.Snapshot()
	monitor.metrics.Set("kouja_ready", boolMetric(snapshot.Ready))
	monitor.metrics.Set("kouja_volumes", float64(snapshot.Volumes))
	monitor.metrics.Set("kouja_exports", float64(snapshot.Exports))
	monitor.metrics.Set("kouja_targets", float64(snapshot.Targets))
	monitor.metrics.Set("kouja_drift_volumes", float64(snapshot.DriftVolumes))
}

func boolMetric(value bool) float64 {
	if value {
		return 1
	}
	return 0
}
