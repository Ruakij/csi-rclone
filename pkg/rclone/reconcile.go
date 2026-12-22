package rclone

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/Ruakij/go-csi-fuse-supervisor/pkg/fusemount"
	"github.com/Ruakij/go-csi-fuse-supervisor/pkg/scope"
	"github.com/Ruakij/go-csi-fuse-supervisor/pkg/supervisor"
	"k8s.io/klog/v2"
)

// DaemonLifetime is auto, systemd or in-container.
var DaemonLifetime = "auto"

// ScopeMemoryMax and ScopeTasksMax limit each rclone scope, 0 means no limit.
var ScopeMemoryMax, ScopeTasksMax uint64

const scopePrefix = "csi-rclone-"

// scopeConfig names the scope of a volume after its state directory. A node
// plugin finds the rclone processes of an earlier instance by these names, so
// they stay as they are.
func scopeConfig(lifetime scope.Lifetime) scope.Config {
	return scope.Config{
		Prefix:      scopePrefix,
		Description: "csi-rclone mount",
		Lifetime:    lifetime,
		MemoryMax:   ScopeMemoryMax,
		TasksMax:    ScopeTasksMax,
		Unit:        func(volumeID string) string { return scopePrefix + volumeDirName(volumeID) + ".scope" },
	}
}

// mounts starts the rclone processes of the node, cleans up the state of volumes that
// are gone, and serializes both with the CSI calls per mount. A mount whose rclone died
// stays dead until a CSI caller stages the volume again.
type mounts struct {
	scopes *scope.Manager
	sup    *supervisor.Supervisor
	// prober answers for every mount point instead of fusemount.Status: a statfs on the
	// mount of an rclone that is stuck never returns, and would hold the lock of its volume forever.
	prober *fusemount.Prober
}

func newMounts(ctx context.Context) (*mounts, error) {
	lifetime, err := scope.ParseLifetime(DaemonLifetime)
	if err != nil {
		return nil, err
	}
	scopes, err := scope.New(ctx, scopeConfig(lifetime))
	if err != nil {
		return nil, err
	}
	m := &mounts{scopes: scopes, prober: fusemount.NewProber(0)}
	m.sup, err = supervisor.New(supervisor.Config{
		Scope: scopes,
		IDs: func() ([]string, error) {
			var ids []string
			for _, st := range loadStates() {
				ids = append(ids, st.VolumeID)
			}
			return ids, nil
		},
		Reconcile: m.reconcile,
		OnError:   func(err error) { klog.Error(err) },
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

// run reconciles mounts until ctx is done. Only the node plugin has StateDir, so the controller skips it.
func (m *mounts) run(ctx context.Context) {
	if _, err := os.Stat(StateDir); err != nil {
		return
	}
	if err := m.scopes.FellBack(); err != nil {
		klog.Warningf("host systemd is unreachable (%v): rclone mounts die with this pod and stay dead until the volumes are staged again, "+
			"pods using them get ENOTCONN", err)
	}
	warnKeptCaches()
	if DirtyCacheMaxAge > 0 {
		var expiry sync.WaitGroup
		defer expiry.Wait()
		expiry.Go(func() { m.expireKeptPeriodically(ctx) })
	}
	m.sup.Run(ctx)
}

// stopScope is usually a no-op: rclone exits on unmount, and the empty scope is collected with it.
func (m *mounts) stopScope(ctx context.Context, volumeID string) {
	if err := m.scopes.Stop(ctx, volumeID); err != nil {
		klog.Warningf("stopping the scope of volume %s: %v", volumeID, err)
	}
}

// live reports whether path is a live FUSE mount. A path that does not answer is not.
func (m *mounts) live(path string) bool {
	s, _ := m.prober.Probe(path)
	return s == fusemount.Live
}

// check probes the mount point of st. A mount of an rclone that still runs is never replaced,
// because every container using it holds a copy of the mount that only lives as long as this rclone,
// and kubelet does not take the copy again for a running pod. So the error says to leave it alone:
// the mount point does not answer, or it is not mounted although rclone runs.
// Callers that stage the volume replace a mount that check reports as not live.
func (m *mounts) check(st volumeState) (fusemount.State, error) {
	s, err := m.prober.Probe(st.StagingPath)
	switch {
	case errors.Is(err, fusemount.ErrHung):
		return s, fmt.Errorf("rclone for volume %s does not answer at %s", st.VolumeID, st.StagingPath)
	case s == fusemount.Other && st.Mounted && m.sup.PID(st.VolumeID) != 0:
		return s, fmt.Errorf("rclone for volume %s runs, but %s is not mounted", st.VolumeID, st.StagingPath)
	}
	return s, nil
}

// reconcile logs a volume whose rclone died, forgets targets and users that kubelet removed,
// and unmounts a volume nothing uses. It never remounts: only staging the volume again does.
// The caller holds the lock.
func (m *mounts) reconcile(ctx context.Context, volumeID string, first bool) {
	// Reloaded under the lock, the volume may have been unstaged or published meanwhile
	st, err := loadState(volumeID)
	if err != nil {
		return
	}

	s, err := m.check(st)
	if err != nil {
		klog.Errorf("leaving it alone: %v", err)
		return
	}
	switch s {
	case fusemount.Live:
		if first {
			klog.Infof("found live mount of volume %s at %s, %s", volumeID, st.StagingPath, st.origin())
		}
	case fusemount.Dead, fusemount.Other:
		// rclone unmounts when stopped with SIGTERM, leaving a plain directory
		if s == fusemount.Other && !st.Mounted {
			return
		}
		klog.Warningf("rclone for volume %s is not running, %s stays dead until the volume is staged again (NodeStageVolume)", volumeID, st.StagingPath)
	case fusemount.Gone:
		// Kubelet removed the staging path rclone is mounted at, the volume is gone
		klog.Infof("removing state of volume %s, %s is gone", volumeID, st.StagingPath)
		m.stopScope(ctx, volumeID)
		if err := removeVolumeDir(volumeID); err != nil {
			klog.Errorf("removing state of volume %s: %v", volumeID, err)
		}
		return
	}

	gone := func(path string) bool {
		s, _ := m.prober.Probe(path)
		return s == fusemount.Gone
	}
	recorded := len(st.Targets) + len(st.Users)
	maps.DeleteFunc(st.Targets, func(target string, _ bool) bool { return gone(target) })
	// Kubelet removed them without unstaging or unpublishing, or the plugin
	// crashed between mounting and recording the first user
	maps.DeleteFunc(st.Users, func(user string, _ struct{}) bool { return gone(user) })
	if len(st.Users) == 0 {
		klog.Infof("unmounting volume %s, nothing uses it", volumeID)
		if err := m.unmount(ctx, volumeID, st.StagingPath); err != nil {
			klog.Errorf("unmounting volume %s: %v", volumeID, err)
		}
		return
	}
	if len(st.Targets)+len(st.Users) != recorded {
		if err := saveState(st); err != nil {
			klog.Errorf("saving state of volume %s: %v", volumeID, err)
		}
	}
}

// origin tells which driver version started the rclone of st and how long ago.
func (st volumeState) origin() string {
	if st.StartedAt.IsZero() {
		return "started by a driver up to 4.2.4, at an unknown time"
	}
	return fmt.Sprintf("started %s ago by driver %s", time.Since(st.StartedAt).Round(time.Minute), st.DriverVersion)
}

// remount replaces the mount of st: it is unmounted, what is left of the old scope is
// stopped so that the new rclone can take its name, and rclone is started again.
func (m *mounts) remount(ctx context.Context, st *volumeState) error {
	if err := m.detach(st.StagingPath); err != nil {
		return err
	}
	if err := m.scopes.Stop(ctx, st.VolumeID); err != nil {
		return err
	}
	// Without a scope, nothing has stopped the old rclone
	if err := m.checkExited(st.VolumeID); err != nil {
		return err
	}
	return m.startRclone(ctx, st)
}

// detach unmounts path lazily. Without the privilege to unmount, as in the sanity tests,
// the kernel answers EPERM for a path that is not mounted as well, which is no failure.
func (m *mounts) detach(path string) error {
	err := fusemount.Unmount(path)
	if errors.Is(err, syscall.EPERM) {
		if s := fusemount.Status(path); s != fusemount.Live && s != fusemount.Dead {
			return nil
		}
	}
	if err == nil {
		// A probe stuck on the old mount says nothing about the next one at path.
		m.prober.Forget(path)
	}
	return err
}
