//go:build linux && live

// The live tests mount with rclone and FUSE, which needs root, /dev/fuse and rclone in PATH,
// in a container with --cap-add SYS_ADMIN --device /dev/fuse:
//
//	go test -tags live -run Live -timeout 30m ./pkg/rclone

package rclone

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

const davAddr = "127.0.0.1:8099"

// pendingWrite is a change of the file f that is not uploaded when rclone dies.
type pendingWrite struct {
	name string
	old  []byte // the remote file before, nil for none
	// write changes the file at path and returns it if it stays open
	write func(t *testing.T, path string) *os.File
	want  []byte // the file after write
	// written is what the file holds when rclone dies, if write does not get as far as want
	written []byte
	// orphaned tells that the file is set aside, since rclone had not closed it
	orphaned bool
	slow     bool // the upload is running when rclone dies
}

func pendingWriteCases() []pendingWrite {
	old := bytes.Repeat([]byte("a"), 1<<20)
	big := bytes.Repeat([]byte("precious"), 4<<20)
	// with returns old with s at off
	with := func(off int, s string) []byte {
		b := make([]byte, max(len(old), off+len(s)))
		copy(b, old)
		copy(b[off:], s)
		return b
	}
	both := with(1000, "FIRST")
	copy(both[500000:], "SECOND")
	open := func(t *testing.T, path string, flags int) *os.File {
		t.Helper()
		f, err := os.OpenFile(path, flags, 0600)
		must(t, err)
		return f
	}
	writeAt := func(t *testing.T, f *os.File, s string, off int64) {
		t.Helper()
		_, err := f.WriteAt([]byte(s), off)
		must(t, err)
	}
	// twice writes FIRST and SECOND, apart in time and in the file
	twice := func(t *testing.T, path string) *os.File {
		f := open(t, path, os.O_RDWR)
		writeAt(t, f, "FIRST", 1000)
		time.Sleep(2 * time.Second)
		writeAt(t, f, "SECOND", 500000)
		return f
	}
	closed := func(write func(t *testing.T, path string)) func(*testing.T, string) *os.File {
		return func(t *testing.T, path string) *os.File {
			write(t, path)
			return nil
		}
	}
	past := time.Date(2020, 1, 2, 3, 4, 5, 6, time.UTC)

	return []pendingWrite{
		{name: "new file, closed", want: []byte("precious"),
			write: closed(func(t *testing.T, path string) { must(t, os.WriteFile(path, []byte("precious"), 0600)) })},
		{name: "new file, open", want: []byte("first second"), orphaned: true,
			write: func(t *testing.T, path string) *os.File {
				f := open(t, path, os.O_CREATE|os.O_WRONLY)
				writeAt(t, f, "first ", 0)
				time.Sleep(2 * time.Second)
				writeAt(t, f, "second", 6)
				return f
			}},
		{name: "changed in place, closed", old: old, want: both,
			write: closed(func(t *testing.T, path string) { must(t, twice(t, path).Close()) })},
		{name: "changed in place, open", old: old, want: both, orphaned: true, write: twice},
		// The cache holds the whole file, so only its modification time tells that it changed
		{name: "half changed after an upload, open", old: old, want: both, written: with(1000, "FIRST"), orphaned: true,
			write: func(t *testing.T, path string) *os.File {
				f := open(t, path, os.O_RDWR)
				writeAt(t, f, "a", 0)
				must(t, f.Close())
				time.Sleep(10 * time.Second)
				f = open(t, path, os.O_RDWR)
				writeAt(t, f, "FIRST", 1000)
				return f
			}},
		{name: "rewritten, closed", old: old, want: []byte("precious"),
			write: closed(func(t *testing.T, path string) { must(t, os.WriteFile(path, []byte("precious"), 0600)) })},
		{name: "rewritten, open", old: old, want: []byte("precious"), orphaned: true,
			write: func(t *testing.T, path string) *os.File {
				f := open(t, path, os.O_WRONLY|os.O_TRUNC)
				writeAt(t, f, "precious", 0)
				return f
			}},
		{name: "appended, closed", old: old, want: with(len(old), "precious"),
			write: closed(func(t *testing.T, path string) {
				f := open(t, path, os.O_WRONLY|os.O_APPEND)
				_, err := f.WriteString("precious")
				must(t, err)
				must(t, f.Close())
			})},
		{name: "appended, open", old: old, want: with(len(old), "precious"), orphaned: true,
			write: func(t *testing.T, path string) *os.File {
				f := open(t, path, os.O_WRONLY|os.O_APPEND)
				_, err := f.WriteString("prec")
				must(t, err)
				time.Sleep(2 * time.Second)
				_, err = f.WriteString("ious")
				must(t, err)
				return f
			}},
		{name: "truncated, closed", old: old, want: old[:1000],
			write: closed(func(t *testing.T, path string) { must(t, os.Truncate(path, 1000)) })},
		// As cp -p and rsync do
		{name: "modification time set while open, closed", old: old, want: both,
			write: closed(func(t *testing.T, path string) {
				f := open(t, path, os.O_RDWR)
				writeAt(t, f, "FIRST", 1000)
				must(t, os.Chtimes(path, past, past))
				writeAt(t, f, "SECOND", 500000)
				must(t, os.Chtimes(path, past, past))
				must(t, f.Close())
			})},
		{name: "modification time set after closing", old: old, want: with(1000, "FIRST"),
			write: closed(func(t *testing.T, path string) {
				f := open(t, path, os.O_RDWR)
				writeAt(t, f, "FIRST", 1000)
				must(t, f.Close())
				must(t, os.Chtimes(path, past, past))
			})},
		{name: "replaced by a renamed file", old: old, want: []byte("precious"),
			write: closed(func(t *testing.T, path string) {
				must(t, os.WriteFile(path+".tmp", []byte("precious"), 0600))
				must(t, os.Rename(path+".tmp", path))
			})},
		{name: "upload running", want: big, slow: true,
			write: closed(func(t *testing.T, path string) { must(t, os.WriteFile(path, big, 0600)) })},
	}
}

// Every pending write either reaches the remote complete or stays on the node, and the remote
// file is never a mix.
func TestLivePendingWrites(t *testing.T) {
	for _, tc := range pendingWriteCases() {
		// Staging again with and without unstaging first
		for _, recovery := range []string{"unstage", "restage"} {
			t.Run(tc.name+"/killed/"+recovery, func(t *testing.T) { testPendingWrite(t, tc, syscall.SIGKILL, recovery) })
		}
		if tc.name == "changed in place, open" {
			t.Run(tc.name+"/terminated/unstage", func(t *testing.T) { testPendingWrite(t, tc, syscall.SIGTERM, "unstage") })
			// The control: without a signal, rclone exits by itself once the file is closed
			t.Run(tc.name+"/unmounted/restage", func(t *testing.T) { testPendingWrite(t, tc, 0, "restage") })
		}
	}
}

func testPendingWrite(t *testing.T, tc pendingWrite, sig syscall.Signal, recovery string) {
	srv := t.TempDir()
	if tc.old != nil {
		must(t, os.WriteFile(filepath.Join(srv, "f"), tc.old, 0600))
	}
	serveArgs := []string{"serve", "webdav", srv, "--addr", davAddr}
	if tc.slow {
		serveArgs = append(serveArgs, "--bwlimit", "2M")
	}
	server := exec.Command("rclone", serveArgs...)
	must(t, server.Start())
	t.Cleanup(func() { _ = server.Process.Kill(); _ = server.Wait() })
	time.Sleep(2 * time.Second)

	StateDir = t.TempDir()
	ns := &nodeServer{mounts: newTestMounts(t)}
	staging := filepath.Join(t.TempDir(), "globalmount")
	stage := func() {
		t.Helper()
		_, err := ns.NodeStageVolume(t.Context(), &csi.NodeStageVolumeRequest{VolumeId: "v", StagingTargetPath: staging,
			VolumeContext:    map[string]string{"remote": "webdav", "remotePath": "", "webdav-url": "http://" + davAddr, "vfs-write-back": "8s"},
			VolumeCapability: mountCapability()})
		must(t, err)
	}
	unstage := func() {
		t.Helper()
		_, err := ns.NodeUnstageVolume(t.Context(), &csi.NodeUnstageVolumeRequest{VolumeId: "v", StagingTargetPath: staging})
		must(t, err)
	}
	stage()
	t.Cleanup(func() {
		if pid := ns.sup.PID("v"); pid != 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		_ = ns.detach(staging)
	})

	f := tc.write(t, filepath.Join(staging, "f"))
	if tc.slow {
		time.Sleep(11 * time.Second)
	} else {
		time.Sleep(time.Second)
	}
	pid := ns.sup.PID("v")
	if pid == 0 {
		t.Fatal("no rclone")
	}
	if got, err := os.ReadFile(filepath.Join(srv, "f")); err == nil && bytes.Equal(got, tc.want) {
		t.Fatal("uploaded before rclone died")
	}
	if sig == 0 {
		must(t, ns.detach(staging))
		must(t, f.Close())
	} else {
		must(t, syscall.Kill(pid, sig))
	}
	for i := 0; ns.sup.PID("v") != 0; i++ {
		if i == 300 {
			t.Fatal("rclone still runs")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if f != nil {
		_ = f.Close()
	}

	if recovery == "unstage" {
		unstage()
	}
	stage()
	time.Sleep(time.Second)
	waitForUploads("v")

	want := "uploaded"
	if tc.orphaned {
		want = "orphaned"
	}
	// Without a signal rclone may finish the close before it exits, the file is then complete
	if got := outcome(t, srv, tc); got != want && (sig != 0 || got != "uploaded") {
		t.Errorf("outcome %s, want %s", got, want)
	} else {
		t.Log("outcome", got)
	}
	unstage()
}

// outcome tells where the write of tc ended up: uploaded, orphaned or left in the cache with
// the remote file unchanged, lost, or torn when the remote file is neither the old nor the new one.
func outcome(t *testing.T, srv string, tc pendingWrite) string {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(srv, "f"))
	switch {
	case err == nil && bytes.Equal(got, tc.want):
		return "uploaded"
	case (err == nil) != (tc.old != nil) || !bytes.Equal(got, tc.old):
		t.Logf("on the server: %d bytes %.40q, %v", len(got), got, err)
		return "torn"
	}
	written := tc.want
	if tc.written != nil {
		written = tc.written
	}
	// holds reports whether b has every byte that the write changed
	holds := func(b []byte) bool {
		for i := range written {
			if (i >= len(tc.old) || written[i] != tc.old[i]) && (i >= len(b) || b[i] != written[i]) {
				return false
			}
		}
		return true
	}
	cache := filepath.Join(volumeDir("v"), "cache")
	for _, place := range []struct{ name, pattern string }{{"orphaned", "orphaned/*/*"}, {"cached", "vfs/*/f"}} {
		paths, err := filepath.Glob(filepath.Join(cache, place.pattern))
		must(t, err)
		for _, path := range paths {
			if data, err := os.ReadFile(path); !strings.HasSuffix(path, ".path") && err == nil && holds(data) {
				return place.name
			}
		}
	}
	return "lost"
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
