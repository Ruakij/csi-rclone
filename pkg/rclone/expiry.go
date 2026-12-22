package rclone

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"k8s.io/klog/v2"
)

// DirtyCacheMaxAge is how long the cache of a removed volume with writes that were not
// uploaded is kept before it is deleted, 0 means forever.
var DirtyCacheMaxAge time.Duration

// keptPath marks a kept directory. It holds the mount ID, which the directory name is only a
// hash of and the lock of the mount needs, and its modification time starts the expiry.
func keptPath(id string) string {
	return filepath.Join(volumeDir(id), "kept")
}

func warnKept(dir string, files int, age time.Duration) {
	klog.Warningf("keeping %s: %d cached files were not uploaded, the oldest untouched for %s", dir, files, age.Round(time.Second))
}

// warnKeptCaches reports the kept directories, so their writes do not go unnoticed.
func warnKeptCaches() {
	dirs, _ := filepath.Glob(filepath.Join(StateDir, "*"))
	for _, dir := range dirs {
		if _, err := os.Stat(filepath.Join(dir, "state.json")); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if files, age := pendingWrites(dir); files > 0 {
			warnKept(dir, files, age)
		}
	}
}

// expireKeptPeriodically deletes expired directories at once and then hourly until ctx is done.
func (m *mounts) expireKeptPeriodically(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		m.expireKept()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *mounts) expireKept() {
	markers, _ := filepath.Glob(filepath.Join(StateDir, "*", "kept"))
	for _, marker := range markers {
		// An unreadable marker leaves its directory, which warnKeptCaches reports
		if id, err := os.ReadFile(marker); err == nil {
			m.expire(string(id))
		}
	}
}

// expire deletes the directory of mount id if it is kept for longer than DirtyCacheMaxAge
// and nothing uses it. Staging holds the same lock, so it never sees a half-deleted directory.
func (m *mounts) expire(id string) {
	m.sup.Lock(id)
	defer m.sup.Unlock(id)

	if _, err := os.Stat(statePath(id)); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	marker, err := os.Stat(keptPath(id))
	if err != nil || time.Since(marker.ModTime()) < DirtyCacheMaxAge || m.sup.PID(id) != 0 {
		return
	}
	dir := volumeDir(id)
	// Fails on a mount point, so nothing is ever deleted through a mount
	if err := os.Remove(mountPath(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		klog.Warningf("not expiring %s: %v", dir, err)
		return
	}
	files, age := pendingWrites(dir)
	klog.Warningf("deleting %s, kept for longer than %s, with its rclone.conf and %d cached files that were never uploaded, the oldest untouched for %s",
		dir, DirtyCacheMaxAge, files, age.Round(time.Second))
	if err := os.RemoveAll(dir); err != nil {
		klog.Errorf("deleting %s: %v", dir, err)
	}
}
