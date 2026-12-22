package rclone

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Ruakij/go-csi-fuse-supervisor/pkg/supervisor"
	"k8s.io/klog/v2"
)

func age(t *testing.T, path string, by time.Duration) {
	t.Helper()
	then := time.Now().Add(-by)
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
}

// stagedDirty is a staged volume with two cached files that are not uploaded, the older one for 3h.
func stagedDirty(t *testing.T, id string) {
	t.Helper()
	meta := filepath.Join(volumeDir(id), "cache", "vfsMeta", "s3")
	if err := os.MkdirAll(meta, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(meta, "a"), filepath.Join(meta, "b"), filepath.Join(volumeDir(id), "rclone.conf")} {
		if err := os.WriteFile(path, []byte(`{"Dirty":true,"secret":"hunter2"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	age(t, filepath.Join(meta, "a"), 3*time.Hour)
	if err := saveState(volumeState{VolumeID: id}); err != nil {
		t.Fatal(err)
	}
}

// keptDirty is a volume removed two hours ago whose cache is kept.
func keptDirty(t *testing.T, id string) {
	t.Helper()
	stagedDirty(t, id)
	if err := removeVolumeDir(id); err != nil {
		t.Fatal(err)
	}
	age(t, keptPath(id), 2*time.Hour)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func setDirtyCacheMaxAge(t *testing.T, maxAge time.Duration) {
	t.Helper()
	old := DirtyCacheMaxAge
	DirtyCacheMaxAge = maxAge
	t.Cleanup(func() { DirtyCacheMaxAge = old })
}

// startAndStop runs what the node plugin does at start: a done context leaves the single pass of it.
func startAndStop(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	newTestMounts(t).run(ctx)
}

func TestKeptCacheIsReported(t *testing.T) {
	StateDir = t.TempDir()
	stagedDirty(t, "pv")
	defer klog.CaptureState().Restore()
	var log bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&log)

	warnKeptCaches()
	if log.Len() != 0 {
		t.Errorf("staged volume is reported: %s", &log)
	}
	for _, report := range []func(){
		func() {
			if err := removeVolumeDir("pv"); err != nil {
				t.Fatal(err)
			}
		},
		func() { startAndStop(t) },
	} {
		log.Reset()
		report()
		want := "keeping " + volumeDir("pv") + ": 2 cached files were not uploaded, the oldest untouched for 3h0m"
		if !strings.Contains(log.String(), want) || strings.Contains(log.String(), "hunter2") {
			t.Errorf("log %q, want %q and no file content", &log, want)
		}
	}
}

func TestDirtyCacheExpiry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		maxAge  time.Duration
		prepare func(*testing.T)
		kept    bool
	}{
		{name: "expired", maxAge: time.Hour},
		{name: "never by default", kept: true},
		{name: "not old enough", maxAge: 3 * time.Hour, kept: true},
		{name: "staged", maxAge: time.Hour, kept: true, prepare: func(t *testing.T) {
			if err := saveState(volumeState{VolumeID: "pv"}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "mount point in use", maxAge: time.Hour, kept: true, prepare: func(t *testing.T) {
			if err := os.MkdirAll(filepath.Join(mountPath("pv"), "file"), 0700); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			StateDir = t.TempDir()
			setDirtyCacheMaxAge(t, tc.maxAge)
			keptDirty(t, "pv")
			if tc.prepare != nil {
				tc.prepare(t)
			}

			startAndStop(t)

			if got := exists(filepath.Join(volumeDir("pv"), "rclone.conf")); got != tc.kept {
				t.Errorf("kept %v, want %v", got, tc.kept)
			}
		})
	}
}

func TestExpiryWaitsForStaging(t *testing.T) {
	StateDir = t.TempDir()
	setDirtyCacheMaxAge(t, time.Hour)
	keptDirty(t, "pv")
	m := newTestMounts(t)

	m.sup.Lock("pv")
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.expireKept()
	}()
	select {
	case <-done:
		t.Error("did not wait for the lock")
	case <-time.After(100 * time.Millisecond):
	}
	if err := saveState(volumeState{VolumeID: "pv"}); err != nil {
		t.Fatal(err)
	}
	m.sup.Unlock("pv")
	<-done

	if !exists(filepath.Join(volumeDir("pv"), "rclone.conf")) {
		t.Error("deleted the directory of a volume staged meanwhile")
	}
}

// In in-container mode an rclone can outlive the removal of its volume, and it still uploads.
func TestExpiryKeepsCacheOfRunningRclone(t *testing.T) {
	StateDir = t.TempDir()
	setDirtyCacheMaxAge(t, time.Hour)
	keptDirty(t, "pv")
	m := newTestMounts(t)
	// Stands for that rclone
	d, err := m.sup.Start(t.Context(), "pv", exec.Command("sleep", "60"), t.TempDir(),
		supervisor.StartOptions{Ready: func(string) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	kill := func() {
		_ = syscall.Kill(d.Pid(), syscall.SIGKILL)
		<-d.Exited()
	}
	t.Cleanup(kill)
	config := filepath.Join(volumeDir("pv"), "rclone.conf")

	m.expireKept()
	if !exists(config) {
		t.Fatal("deleted the directory under a running rclone")
	}
	kill()
	m.expireKept()
	if exists(config) {
		t.Error("kept after rclone exited")
	}
}

func TestStageAttemptRestartsExpiry(t *testing.T) {
	StateDir = t.TempDir()
	fakeRclone(t)
	setDirtyCacheMaxAge(t, time.Hour)
	keptDirty(t, "pv")
	m := newTestMounts(t)

	if err := m.mount(t.Context(), "pv", t.TempDir(), rcloneArgs{remote: "s3"}); err == nil {
		t.Fatal("mounted without rclone")
	}
	m.expireKept()

	if !exists(filepath.Join(volumeDir("pv"), "cache")) {
		t.Error("deleted right after a stage attempt")
	}
}
