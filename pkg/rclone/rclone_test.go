package rclone

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Ruakij/go-csi-fuse-supervisor/pkg/scope"
	"github.com/Ruakij/go-csi-fuse-supervisor/pkg/supervisor"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

// inContainer keeps rclone in the process of the test, which has no host systemd.
func inContainer(t *testing.T) {
	t.Helper()
	old := DaemonLifetime
	DaemonLifetime = "in-container"
	t.Cleanup(func() { DaemonLifetime = old })
}

func newTestMounts(t *testing.T) *mounts {
	t.Helper()
	inContainer(t)
	m, err := newMounts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestState(t *testing.T) {
	StateDir = t.TempDir()
	const id = "pvc-1/with:odd chars"
	if err := os.MkdirAll(volumeDir(id), 0700); err != nil {
		t.Fatal(err)
	}
	want := volumeState{VolumeID: id, StagingPath: mountPath(id), Args: []string{"mount", "a:b"}, Env: []string{"RCLONE_X=1"},
		Users: map[string]struct{}{"/staging": {}}, Targets: map[string]bool{"/t": true},
		DriverVersion: "v4.3.0", StartedAt: time.Now().Add(-90 * time.Minute).UTC()}
	if err := saveState(want); err != nil {
		t.Fatal(err)
	}
	if states := loadStates(); len(states) != 1 || !reflect.DeepEqual(states[0], want) {
		t.Errorf("loadStates() = %+v, want [%+v]", states, want)
	}
	if got, want := want.origin(), "started 1h30m0s ago by driver v4.3.0"; got != want {
		t.Errorf("origin() = %q, want %q", got, want)
	}
	if fi, err := os.Stat(statePath(id)); err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("state file: %v, %v", fi, err)
	}

	m := newTestMounts(t)
	for _, path := range []string{"/staging", "/t"} {
		st, ok := m.lockMountOf(path)
		if !ok || st.VolumeID != id {
			t.Fatalf("lockMountOf(%s) = %v, %v", path, st.VolumeID, ok)
		}
		m.sup.Unlock(id)
	}
	if _, ok := m.lockMountOf("/other"); ok {
		t.Error("lockMountOf(/other) found a mount")
	}
}

func TestLegacyState(t *testing.T) {
	StateDir = t.TempDir()
	if err := os.MkdirAll(volumeDir("pv"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath("pv"), []byte(`{"volumeID":"pv","stagingPath":"/kubelet/globalmount"}`), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := loadState("pv")
	if _, ok := st.Users["/kubelet/globalmount"]; err != nil || !ok || len(st.Users) != 1 {
		t.Errorf("4.0.0 state users = %v, %v", st.Users, err)
	}
}

// The names of scopes and state files are how a new node plugin finds the rclone
// processes of the old one, so they are pinned to what earlier releases wrote: the
// reference functions and the literals below are theirs.
var compatIDs = map[string]string{
	"pv":                   "0717031b935f131e",
	"pvc-1/with:odd chars": "487013acf7c4cc7e",
	"e2e-shared":           "513b83f92617d9f4",
	"0b8e5c7a9d3f41e2a6b0c8d7e5f4a3b2c1d0e9f8a7b6c5d4e3f2a1b0c9d8e7f6": "d9bfa789cf39e28e",
	"": "e3b0c44298fc1c14",
}

func legacyVolumeDir(volumeID string) string {
	sum := sha256.Sum256([]byte(volumeID))
	return filepath.Join(StateDir, hex.EncodeToString(sum[:8]))
}

func legacyScopeName(volumeID string) string {
	return "csi-rclone-" + filepath.Base(legacyVolumeDir(volumeID)) + ".scope"
}

func legacyStatePath(volumeID string) string {
	return filepath.Join(legacyVolumeDir(volumeID), "state.json")
}

func TestScopeNameCompat(t *testing.T) {
	StateDir = t.TempDir()
	cfg := scopeConfig(scope.InContainer)
	m, err := scope.New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	for id, hash := range compatIDs {
		got, err := m.Unit(id)
		want := "csi-rclone-" + hash + ".scope"
		if err != nil || got != want || got != legacyScopeName(id) {
			t.Errorf("scope of %q = %q, %v; want %q, legacy %q", id, got, err, want, legacyScopeName(id))
		}
	}
	if cfg.Description != "csi-rclone mount" {
		t.Errorf("scope description = %q", cfg.Description)
	}
}

func TestStateLayoutCompat(t *testing.T) {
	StateDir = t.TempDir()
	store := stateStore()
	for id, hash := range compatIDs {
		if got, want := store.Path(id), filepath.Join(StateDir, hash, "state.json"); got != want || got != legacyStatePath(id) {
			t.Errorf("state path of %q = %q, want %q, legacy %q", id, got, want, legacyStatePath(id))
		}
	}

	// A state file written the way earlier releases wrote it is found by the glob.
	const id = "pvc-1/with:odd chars"
	if err := os.MkdirAll(legacyVolumeDir(id), 0700); err != nil {
		t.Fatal(err)
	}
	data := `{"volumeID":"` + id + `","stagingPath":"/kubelet/globalmount","users":{"/kubelet/globalmount":{}},"mounted":true}`
	if err := os.WriteFile(legacyStatePath(id), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if states := loadStates(); len(states) != 1 || states[0].VolumeID != id || !states[0].Mounted {
		t.Errorf("loadStates() = %+v", states)
	}
}

// A mount point that is not mounted is repaired only once rclone is gone: an rclone that
// runs may serve pods through copies of its mount that a new mount would not reach.
func TestCheckLeavesRunningRcloneAlone(t *testing.T) {
	StateDir = t.TempDir()
	m := newTestMounts(t)
	mountPoint := t.TempDir()
	cmd := exec.Command("sleep", "60")
	d, err := m.sup.Start(t.Context(), "pv", cmd, mountPoint, supervisor.StartOptions{Ready: func(string) bool { return true }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	st := volumeState{VolumeID: "pv", StagingPath: mountPoint, Mounted: true}

	if _, err := m.check(st); err == nil {
		t.Error("check of an unmounted mount point of a running rclone: no error, it would be replaced")
	}
	// A mount that never came up has no rclone serving it
	if _, err := m.check(volumeState{VolumeID: "pv", StagingPath: mountPoint}); err != nil {
		t.Errorf("check of a mount that never came up: %v", err)
	}

	_ = cmd.Process.Kill()
	select {
	case <-d.Exited():
	case <-time.After(10 * time.Second):
		t.Fatal("rclone did not exit")
	}
	if _, err := m.check(st); err != nil {
		t.Errorf("check after rclone exited: %v", err)
	}
}

// fakeRclone stands in for rclone: it records the arguments of each start as a line of the returned file and exits at once.
func fakeRclone(t *testing.T) string {
	t.Helper()
	dir, marker := t.TempDir(), filepath.Join(t.TempDir(), "started")
	script := "#!/bin/sh\necho \"$@\" >> " + marker + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "rclone"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}

// deadMountState is a volume whose rclone is gone: the staging path is a plain directory although the state says it was mounted.
func deadMountState(t *testing.T) volumeState {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("fusemount tells mount states apart on Linux only")
	}
	StateDir = t.TempDir()
	staging := t.TempDir()
	st := volumeState{VolumeID: "pv", StagingPath: staging, Mounted: true, Args: []string{"mount"},
		Users: map[string]struct{}{staging: {}, "/gone/user": {}}, Targets: map[string]bool{"/gone/target": false}}
	if err := os.MkdirAll(volumeDir(st.VolumeID), 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveState(st); err != nil {
		t.Fatal(err)
	}
	return st
}

// Only staging the volume again replaces a mount whose rclone died, the reconciler
// forgets what kubelet removed and leaves the rest.
func TestReconcileLeavesDeadMountAlone(t *testing.T) {
	st := deadMountState(t)
	marker := fakeRclone(t)
	m := newTestMounts(t)

	m.reconcile(t.Context(), st.VolumeID, false)

	if _, err := os.Stat(marker); err == nil {
		t.Error("reconcile started rclone for a dead mount")
	}
	got, err := loadState(st.VolumeID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Users[st.StagingPath]; !ok || len(got.Users) != 1 || len(got.Targets) != 0 || !got.Mounted {
		t.Errorf("state after reconcile = %+v", got)
	}
}

func TestEnsureLiveRemountsDeadMount(t *testing.T) {
	st := deadMountState(t)
	marker := fakeRclone(t)
	m := newTestMounts(t)

	// The fake rclone exits at once, so the remount fails, but it was tried
	err := m.ensureLive(t.Context(), &st)
	if status.Code(err) != codes.Internal {
		t.Errorf("ensureLive() = %v, want Internal", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Error("ensureLive did not start rclone for a dead mount")
	}
}

// NodeUnstageVolume of a dead mount drains uploads first, and the rc socket of a killed rclone stays behind.
func TestWaitForUploadsReturnsForDeadRclone(t *testing.T) {
	// Short, as the path of a unix socket is limited to about 100 bytes
	dir, err := os.MkdirTemp("/tmp", "rc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	StateDir = dir
	if err := os.MkdirAll(volumeDir("pv"), 0700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", rcSocket("pv"))
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()

	done := make(chan struct{})
	go func() { waitForUploads("pv"); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("waitForUploads hangs on a socket nobody listens on")
	}
}

// rclone trims section names, so "[ local ]" is the remote local. Mounting it as the
// on-the-fly backend :local: instead would give the pod a directory of the node.
func TestMountUsesTheValidatedRemote(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("mounting needs Linux")
	}
	for _, tc := range []struct{ remote, configData, want string }{
		{"local", "[ local ]\ntype = s3\n", "local:/etc"},
		{"store", "[store]\ntype = s3\n", "store:/etc"},
		// A section name in a comment is no section
		{"s3", "# [s3]\n[store]\ntype = s3\n", ":s3:/etc"},
	} {
		StateDir = t.TempDir()
		marker := fakeRclone(t)
		m := newTestMounts(t)
		a, err := extractFlags(map[string]string{"remote": tc.remote, "remotePath": "/etc", "configData": tc.configData}, nil)
		if err != nil {
			t.Fatal(err)
		}
		// The fake rclone records its arguments and fails the mount
		mountErr := m.mountRclone(t.Context(), "pv", a, filepath.Join(t.TempDir(), "mnt"))
		started, err := os.ReadFile(marker)
		if args := strings.Fields(string(started)); err != nil || len(args) < 2 || args[1] != tc.want {
			t.Errorf("remote %q with %q started rclone %v (%v), want remote %q", tc.remote, tc.configData, args, mountErr, tc.want)
		}
	}
}

// A killed rclone leaves writes it did not upload in its cache, which the next rclone of the
// volume uploads, whether kubelet unstages the volume or removes its staging path.
func TestRemovedVolumeKeepsPendingWrites(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("unmounting needs Linux")
	}
	remove := map[string]func(*testing.T, *mounts, volumeState){
		"unstage": func(t *testing.T, m *mounts, st volumeState) {
			ns := &nodeServer{mounts: m}
			req := &csi.NodeUnstageVolumeRequest{VolumeId: st.VolumeID, StagingTargetPath: st.StagingPath}
			if _, err := ns.NodeUnstageVolume(t.Context(), req); err != nil {
				t.Fatal(err)
			}
		},
		"staging path gone": func(t *testing.T, m *mounts, st volumeState) {
			if err := os.Remove(st.StagingPath); err != nil {
				t.Fatal(err)
			}
			m.reconcile(t.Context(), st.VolumeID, false)
		},
	}
	for how, removeVolume := range remove {
		for _, tc := range []struct {
			name  string
			cache map[string]string
			kept  bool
		}{
			{"dirty", map[string]string{"vfsMeta/s3/file": `{"Dirty":true}`}, true},
			{"cut off", map[string]string{"vfsMeta/s3/file": `{"Dir`}, true},
			{"no metadata", map[string]string{"vfs/s3/file": "data"}, true},
			{"set aside", map[string]string{"orphaned/time/s3/file": "data"}, true},
			{"uploaded", map[string]string{"vfs/s3/file": "data", "vfsMeta/s3/file": `{"Dirty":false}`}, false},
		} {
			t.Run(how+", "+tc.name, func(t *testing.T) {
				StateDir = t.TempDir()
				staging := t.TempDir()
				st := volumeState{VolumeID: "pv", StagingPath: staging, Mounted: true, Users: map[string]struct{}{staging: {}}}
				files := map[string]string{filepath.Join(volumeDir("pv"), "rclone.conf"): "[s3]"}
				for name, data := range tc.cache {
					files[filepath.Join(volumeDir("pv"), "cache", name)] = data
				}
				writeFiles(t, files)
				if err := saveState(st); err != nil {
					t.Fatal(err)
				}

				removeVolume(t, newTestMounts(t), st)

				if _, err := loadState("pv"); err == nil {
					t.Error("state is left")
				}
				for path := range files {
					if _, err := os.Stat(path); (err == nil) != tc.kept {
						t.Errorf("%s: %v, want kept %v", path, err, tc.kept)
					}
				}
			})
		}
	}
}

func writeFiles(t *testing.T, files map[string]string) {
	t.Helper()
	for path, data := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// rclone deletes cached data without readable metadata at its start, and it may be the only
// copy of a write.
func TestStartSetsAsideUnreadableCache(t *testing.T) {
	StateDir = t.TempDir()
	marker := fakeRclone(t)
	m := newTestMounts(t)
	cache := filepath.Join(volumeDir("pv"), "cache")
	start := func() {
		t.Helper()
		err := m.startRclone(t.Context(), &volumeState{VolumeID: "pv", StagingPath: t.TempDir()})
		if _, serr := os.Stat(marker); err == nil || serr != nil {
			t.Fatalf("startRclone() = %v, want a failed rclone (%v)", err, serr)
		}
	}
	// About as long as a path may be
	limit := 4095
	if runtime.GOOS == "darwin" {
		// Less the /private that /var links to
		limit = 1000
	}
	long := filepath.Join(cache, "vfs/s3")
	for len(long) < limit-250 {
		long = filepath.Join(long, strings.Repeat("d", 200))
	}
	long = filepath.Join(long, strings.Repeat("f", limit-len(long)-1))
	full := `"ModTime":"2026-12-22T23:46:20.372966979Z","ATime":"2026-12-22T23:46:20Z","Size":5,"Rs":[{"Pos":0,"Size":5}],"Fingerprint":"5"`
	writeFiles(t, map[string]string{
		filepath.Join(cache, "vfs/s3/no meta"):         "first",
		filepath.Join(cache, "vfs/s3/dir/cut off"):     "cut off",
		filepath.Join(cache, "vfsMeta/s3/dir/cut off"): `{"Dir`,
		filepath.Join(cache, "vfs/s3/wrong type"):      "wrong type",
		filepath.Join(cache, "vfsMeta/s3/wrong type"):  `{"Size":8,"Fingerprint":5,"Dirty":true}`,
		filepath.Join(cache, "vfs/s3/linked"):          "linked",
		long:                                           "long",
		filepath.Join(cache, "vfs/s3/dirty"):           "dirty",
		filepath.Join(cache, "vfsMeta/s3/dirty"):       "{" + full + `,"Dirty":true}`,
		filepath.Join(cache, "vfs/s3/clean"):           "clean",
		filepath.Join(cache, "vfsMeta/s3/clean"):       "{" + full + `,"Dirty":false}`,
	})
	if err := os.Symlink("dirty", filepath.Join(cache, "vfsMeta/s3/linked")); err != nil {
		t.Fatal(err)
	}
	closedAt(t, filepath.Join(cache, "vfs/s3/dirty"), "2026-12-22T23:46:20.372966979Z")
	// The warning has to say that copying a set aside file back can destroy the remote one
	restore := klog.CaptureState()
	var log bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&log)
	start()
	restore.Restore()
	if want := "compare each with the remote file before copying anything"; !strings.Contains(log.String(), want) {
		t.Errorf("log %q, want %q", &log, want)
	}
	writeFiles(t, map[string]string{filepath.Join(cache, "vfs/s3/no meta"): "second"})
	start()

	// The path a set aside file had, and its content
	got := map[string]string{}
	paths, err := filepath.Glob(filepath.Join(cache, "orphaned", "*", "*.path"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		name, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(strings.TrimSuffix(path, ".path"))
		if err != nil {
			t.Fatal(err)
		}
		got[string(data)] = strings.TrimSuffix(string(name), "\n")
	}
	longName, err := filepath.Rel(filepath.Join(cache, "vfs"), long)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"first": "s3/no meta", "second": "s3/no meta", "cut off": "s3/dir/cut off",
		"wrong type": "s3/wrong type", "linked": "s3/linked", "long": longName}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("set aside %q, want %q", got, want)
	}
	// Six set aside, one dirty, and three metadata without data, which a real rclone removes.
	// The files beside the set aside ones do not count.
	if files, _ := pendingWrites(volumeDir("pv")); files != 10 {
		t.Errorf("%d pending files, want 10", files)
	}
	for _, name := range []string{"dirty", "clean"} {
		if data, err := os.ReadFile(filepath.Join(cache, "vfs/s3", name)); string(data) != name {
			t.Errorf("%s: %q, %v", name, data, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(cache, "orphaned")); err != nil || fi.Mode().Perm() != 0700 {
		t.Errorf("orphaned: %v, %v", fi, err)
	}
}

// closedAt gives the cached file at path the time rclone sets when it closes it.
func closedAt(t *testing.T, path, modTime string) {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, modTime)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// rclone fetches what it lacks from the remote over a dirty file, then uploads it.
func TestStartSetsAsideIncompleteCache(t *testing.T) {
	StateDir = t.TempDir()
	fakeRclone(t)
	m := newTestMounts(t)
	cache := filepath.Join(volumeDir("pv"), "cache")
	const saved = "2026-12-22T23:46:20.372966979Z"
	// Each cached file has 10 bytes
	files := map[string]struct {
		size   int
		open   bool // changed after the metadata was saved
		upload bool
	}{
		"closed":              {10, false, true},
		"shorter than closed": {20, false, false}, // the end lost in a node crash
		"longer than closed":  {5, false, false},
		"open":                {10, true, false},
	}
	want := []string{}
	for name, f := range files {
		data := filepath.Join(cache, "vfs/s3", name)
		writeFiles(t, map[string]string{
			data:                                     "0123456789",
			filepath.Join(cache, "vfsMeta/s3", name): fmt.Sprintf(`{"ModTime":%q,"Size":%d,"Rs":[{"Pos":0,"Size":%[2]d}],"Dirty":true}`, saved, f.size),
		})
		if !f.open {
			closedAt(t, data, saved)
		}
		if !f.upload {
			want = append(want, "s3/"+name+"\n")
		}
	}
	if err := m.startRclone(t.Context(), &volumeState{VolumeID: "pv", StagingPath: t.TempDir()}); err == nil {
		t.Fatal("want a failed rclone")
	}

	got := []string{}
	paths, err := filepath.Glob(filepath.Join(cache, "orphaned", "*", "*.path"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		name, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(name))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("set aside %q, want %q", got, want)
	}
}

// Two rclones on one cache would set aside, upload or delete what the other one writes.
func TestStageWaitsForEarlierRclone(t *testing.T) {
	a := rcloneArgs{remote: "s3", configData: "[s3]\ntype = s3\n", configRemote: true}
	for name, setup := range map[string]func(*testing.T) (volumeState, func(*mounts) error){
		"new mount": func(t *testing.T) (volumeState, func(*mounts) error) {
			if runtime.GOOS != "linux" {
				t.Skip("mounting needs Linux")
			}
			StateDir = t.TempDir()
			st := volumeState{VolumeID: "pv", StagingPath: t.TempDir()}
			return st, func(m *mounts) error { return m.mountRclone(t.Context(), st.VolumeID, a, st.StagingPath) }
		},
		"remount": func(t *testing.T) (volumeState, func(*mounts) error) {
			st := deadMountState(t)
			// As a plugin restart during a mount leaves it, so that the running rclone does not
			// count as one that serves the mount
			st.Mounted = false
			if err := saveState(st); err != nil {
				t.Fatal(err)
			}
			return st, func(m *mounts) error { return m.ensureLive(t.Context(), &st) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			st, stage := setup(t)
			marker := fakeRclone(t)
			m := newTestMounts(t)
			// Stands for an rclone that has not exited yet
			d, err := m.sup.Start(t.Context(), st.VolumeID, exec.Command("sleep", "60"), t.TempDir(),
				supervisor.StartOptions{Ready: func(string) bool { return true }})
			if err != nil {
				t.Fatal(err)
			}
			kill := func() {
				_ = syscall.Kill(d.Pid(), syscall.SIGKILL)
				<-d.Exited()
			}
			t.Cleanup(kill)
			config := filepath.Join(volumeDir(st.VolumeID), "rclone.conf")
			data := filepath.Join(volumeDir(st.VolumeID), "cache", "vfs", "s3", "file")
			writeFiles(t, map[string]string{config: "old", data: "data"})

			if err := stage(m); status.Code(err) != codes.Unavailable {
				t.Errorf("stage with a running rclone: %v, want Unavailable", err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("a second rclone was started: %v", err)
			}
			for path, want := range map[string]string{config: "old", data: "data"} {
				if got, err := os.ReadFile(path); string(got) != want {
					t.Errorf("%s: %q, %v", path, got, err)
				}
			}

			kill()
			_ = stage(m)
			if _, err := os.Stat(marker); err != nil {
				t.Errorf("rclone not started after the earlier one exited: %v", err)
			}
		})
	}
}

// Without state, no unstage or reconcile finds the volume again to remove its credentials.
func TestFailedMountRemovesConfig(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("mounting needs Linux")
	}
	// Each prepares a failure and returns the mount point
	for name, prepare := range map[string]func(*testing.T) string{
		"rclone": func(t *testing.T) string { return filepath.Join(t.TempDir(), "mnt") },
		"mount point": func(t *testing.T) string {
			file := filepath.Join(t.TempDir(), "file")
			writeFiles(t, map[string]string{file: ""})
			return filepath.Join(file, "mnt")
		},
		"state": func(t *testing.T) string {
			if err := os.MkdirAll(statePath("pv"), 0700); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(t.TempDir(), "mnt")
		},
	} {
		t.Run(name, func(t *testing.T) {
			StateDir = t.TempDir()
			marker := fakeRclone(t)
			m := newTestMounts(t)

			err := m.mount(t.Context(), "pv", prepare(t), rcloneArgs{remote: "s3", configData: "[s3]\ntype = s3\n", configRemote: true})
			if err == nil {
				t.Fatal("mounted")
			}
			if _, err := os.Stat(marker); (err == nil) != (name == "rclone") {
				t.Fatalf("rclone started: %v", err)
			}
			if _, err := os.Stat(filepath.Join(volumeDir("pv"), "rclone.conf")); !os.IsNotExist(err) {
				t.Errorf("rclone.conf is left: %v", err)
			}
		})
	}
}
