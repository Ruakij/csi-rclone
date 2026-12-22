package rclone

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ruakij/go-csi-fuse-supervisor/pkg/state"
	"github.com/Ruakij/go-csi-fuse-supervisor/pkg/supervisor"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

// StateDir holds a directory per rclone mount with its mount point, config, rc socket and VFS cache.
var StateDir = "/var/lib/csi-rclone"

// volumeDirName is a hash, because volume IDs may contain any character
// and the rc socket path has to stay short.
func volumeDirName(volumeID string) string {
	sum := sha256.Sum256([]byte(volumeID))
	return hex.EncodeToString(sum[:8])
}

func volumeDir(volumeID string) string {
	return filepath.Join(StateDir, volumeDirName(volumeID))
}

func rcSocket(volumeID string) string {
	return filepath.Join(volumeDir(volumeID), "rc.sock")
}

// volumeState is everything a later plugin instance needs to mount an rclone
// mount again. Kubelet only passes secrets and volume context to NodeStageVolume.
type volumeState struct {
	// VolumeID names the mount, see mountID
	VolumeID string `json:"volumeID"`
	// StagingPath is where rclone is mounted: the kubelet staging path of a persistent volume, or
	// mountPath. Mounts of 4.1.0 to 4.2.x used mountPath for persistent volumes as well, and may be shared by several.
	StagingPath string   `json:"stagingPath"`
	Args        []string `json:"args"`
	Env         []string `json:"env"`
	// Users are the kubelet staging paths of persistent volumes and the targets
	// of ephemeral volumes on this mount. The last one to leave unmounts it.
	Users map[string]struct{} `json:"users,omitempty"`
	// Targets maps each publish target to whether it is bound read-only
	Targets map[string]bool `json:"targets,omitempty"`
	// Mounted tells an rclone that exited cleanly apart from a mount that never came up
	Mounted bool `json:"mounted,omitempty"`
	// DriverVersion and StartedAt tell how old the running rclone is: a live mount
	// survives plugin upgrades until the pods using it stop. Empty for mounts of 4.2.4 and earlier.
	DriverVersion string    `json:"driverVersion,omitempty"`
	StartedAt     time.Time `json:"startedAt,omitzero"`
}

func statePath(volumeID string) string {
	return filepath.Join(volumeDir(volumeID), "state.json")
}

// stateStore is built per use, since StateDir is set after package initialization.
// It writes atomically, so neither a crash nor a reconcile pass sees a half-written file.
func stateStore() *state.Store[volumeState] {
	return &state.Store[volumeState]{Path: statePath, Glob: filepath.Join(StateDir, "*", "state.json")}
}

func saveState(st volumeState) error {
	return stateStore().Save(st.VolumeID, st)
}

func loadState(volumeID string) (volumeState, error) {
	st, err := stateStore().Load(volumeID)
	if err == nil {
		st.addLegacyUser()
	}
	return st, err
}

// addLegacyUser gives a state of 4.0.0 its user: that release mounted rclone at the
// kubelet staging path, its only user.
func (st *volumeState) addLegacyUser() {
	if st.Users == nil && st.StagingPath != mountPath(st.VolumeID) {
		st.Users = map[string]struct{}{st.StagingPath: {}}
	}
}

// mountPath is where rclone is mounted for ephemeral volumes, and bound from into their target paths.
func mountPath(volumeID string) string {
	return filepath.Join(volumeDir(volumeID), "mnt")
}

func (st volumeState) uses(path string) bool {
	_, user := st.Users[path]
	_, target := st.Targets[path]
	return user || target
}

// lockMountOf finds the mount that path uses or is bound from, and returns it locked.
func (m *mounts) lockMountOf(path string) (volumeState, bool) {
	for _, found := range loadStates() {
		if !found.uses(path) {
			continue
		}
		m.sup.Lock(found.VolumeID)
		// Reloaded under the lock, path may have left meanwhile
		if st, err := loadState(found.VolumeID); err == nil && st.uses(path) {
			return st, true
		}
		m.sup.Unlock(found.VolumeID)
	}
	return volumeState{}, false
}

// loadStates skips unreadable files, so one of them cannot keep every other volume from being reconciled.
func loadStates() []volumeState {
	states, errs := stateStore().LoadAll()
	for _, err := range errs {
		klog.Errorf("skipping state: %v", err)
	}
	for i := range states {
		states[i].addLegacyUser()
	}
	return states
}

// mount starts rclone for a volume at mountPoint.
func (m *mounts) mount(ctx context.Context, volumeID, mountPoint string, a rcloneArgs) error {
	// A stage attempt restarts the expiry of a kept cache, also when it fails
	now := time.Now()
	_ = os.Chtimes(keptPath(volumeID), now, now)
	if err := m.checkExited(volumeID); err != nil {
		return err
	}
	dir := volumeDir(volumeID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	defaultFlags := map[string]string{}
	defaultFlags["cache-info-age"] = "72h"
	defaultFlags["cache-chunk-clean-interval"] = "15m"
	defaultFlags["dir-cache-time"] = "5s"
	defaultFlags["vfs-cache-mode"] = "writes"
	defaultFlags["cache-dir"] = filepath.Join(dir, "cache")
	defaultFlags["allow-non-empty"] = "true"
	defaultFlags["allow-other"] = "true"

	remoteWithPath := fmt.Sprintf(":%s:%s", a.remote, a.remotePath)
	if a.configRemote {
		remoteWithPath = fmt.Sprintf("%s:%s", a.remote, a.remotePath)
		klog.V(4).Infof("remote %s found in configData, remoteWithPath set to %s", a.remote, remoteWithPath)
	}

	// rclone mount remote:path /path/to/mountpoint [flags]
	st := volumeState{VolumeID: volumeID, StagingPath: mountPoint}
	st.Args = []string{
		"mount",
		remoteWithPath,
		mountPoint,
		"--rc",
		"--rc-addr=unix://" + rcSocket(volumeID),
		"--log-file=" + filepath.Join(dir, "rclone.log"),
		"--log-file-max-size=10M",
		"--log-file-max-backups=1",
	}

	// Command line flags take precedence over the RCLONE_* environment set from flags
	if a.readOnly {
		st.Args = append(st.Args, "--read-only")
	}

	// rclone writes refreshed tokens back into the config, so it stays until NodeUnstageVolume
	if a.configData != "" {
		configFile := filepath.Join(dir, "rclone.conf")
		// Only the state of a running rclone leads to the removal of the credentials later
		defer func() {
			if !st.Mounted {
				_ = os.Remove(configFile)
			}
		}()
		if err := os.WriteFile(configFile, []byte(a.configData), 0600); err != nil {
			return err
		}
		st.Args = append(st.Args, "--config", configFile)
	} else {
		// Disable "config not found" notice
		st.Args = append(st.Args, "--config=")
	}

	// Add default flags
	for k, v := range defaultFlags {
		// Exclude overriden flags
		if _, ok := a.flags[k]; !ok {
			st.Env = append(st.Env, fmt.Sprintf("%s=%s", flagToEnvName(k), v))
		}
	}

	// Add user supplied flags
	for k, v := range a.flags {
		st.Env = append(st.Env, fmt.Sprintf("%s=%s", flagToEnvName(k), v))
	}

	if err := os.MkdirAll(mountPoint, 0750); err != nil {
		return err
	}

	// Saved before rclone starts: a crash in between leaves state for a mount
	// that never came up, which reconcile ignores. The reverse order would leave
	// a mount nothing knows to stage again or to clean up.
	if err := saveState(st); err != nil {
		return err
	}
	if err := m.startRclone(ctx, &st); err != nil {
		_ = os.Remove(statePath(volumeID))
		return err
	}
	st.Mounted = true
	return saveState(st)
}

const mountWaitTimeout = time.Minute

// checkExited fails while an earlier rclone of the mount id runs: it reads and writes the
// cache and rclone.conf that a new one takes over.
func (m *mounts) checkExited(id string) error {
	if pid := m.sup.PID(id); pid != 0 {
		return status.Errorf(codes.Unavailable, "an earlier rclone of volume %s still runs (pid %d), try again once it has exited", id, pid)
	}
	return nil
}

// startRclone returns once rclone serves the mount point, and records in st which driver started it when.
func (m *mounts) startRclone(ctx context.Context, st *volumeState) error {
	logFile := filepath.Join(volumeDir(st.VolumeID), "rclone.log")
	var logOffset int64
	if fi, err := os.Stat(logFile); err == nil {
		logOffset = fi.Size()
	}

	// Left over if rclone was killed
	_ = os.Remove(rcSocket(st.VolumeID))

	if err := setAside(volumeDir(st.VolumeID)); err != nil {
		return fmt.Errorf("setting aside cached files that rclone would delete or upload in part: %w", err)
	}

	klog.V(4).Infof("executing rclone %v", st.Args)
	cmd := exec.Command("rclone", st.Args...)
	cmd.Env = append(os.Environ(), st.Env...)
	// stdio stays /dev/null: rclone outlives the plugin, and writing to a pipe to it kills rclone with SIGPIPE
	d, err := m.sup.Start(ctx, st.VolumeID, cmd, st.StagingPath, supervisor.StartOptions{
		Timeout: mountWaitTimeout,
		OnExit: func(err error) {
			klog.V(4).Infof("rclone for volume %s exited: %v", st.VolumeID, err)
		},
	})
	if err != nil {
		return fmt.Errorf("mounting failed: %w, rclone log: %q", err, readLog(logFile, logOffset))
	}
	klog.V(4).Infof("mounted volume %s at %s (pid %d)", st.VolumeID, st.StagingPath, d.Pid())
	st.DriverVersion = DriverVersion
	st.StartedAt = time.Now().UTC()
	return nil
}

// readLog returns the end of what rclone logged from offset on.
func readLog(path string, offset int64) string {
	const max = 2048
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size()-offset > max {
		offset = fi.Size() - max
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	data, _ := io.ReadAll(f)
	return strings.TrimSpace(string(data))
}

// https://rclone.org/rc/#core-stats
type rcCoreStatsResponse struct {
	// an array of currently active file transfers
	Transferring map[string]interface{} `json:"transferring"`
}

// https://rclone.org/rc/#vfs-stats
type rcVfsStatsResponse struct {
	DiskCache struct {
		UploadsInProgress int64 `json:"uploadsInProgress"`
		UploadsQueued     int64 `json:"uploadsQueued"`
	} `json:"diskCache"`
}

// waitForUploads blocks until rclone has no transfers or queued uploads left, for at most an hour.
func waitForUploads(volumeID string) {
	socket := rcSocket(volumeID)
	if _, err := os.Stat(socket); err != nil {
		return
	}

	for deadline := time.Now().Add(time.Hour); time.Now().Before(deadline); time.Sleep(5 * time.Second) {
		out, err := RcloneRPC(socket, "core/stats", "{}")
		if err == nil {
			var coreStats rcCoreStatsResponse
			if json.Unmarshal([]byte(out), &coreStats) == nil && len(coreStats.Transferring) > 0 {
				continue
			}
		}

		out, err = RcloneRPC(socket, "vfs/stats", "{}")
		if err == nil {
			var vfsStats rcVfsStatsResponse
			if json.Unmarshal([]byte(out), &vfsStats) == nil &&
				(vfsStats.DiskCache.UploadsInProgress > 0 || vfsStats.DiskCache.UploadsQueued > 0) {
				continue
			}
		}

		return
	}
	klog.Warningf("volume %s still has uploads pending after an hour, unmounting anyway", volumeID)
}

const rcTimeout = 30 * time.Second

// RcloneRPC calls the rclone rc server listening on socket
func RcloneRPC(socket string, method string, input string) (output string, err error) {
	req, err := http.NewRequest("POST", "http://rclone/"+method, strings.NewReader(input))
	if err != nil {
		return "", fmt.Errorf("cannot create HTTP request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	// An rclone that is stuck accepts the connection and never answers
	client := &http.Client{Timeout: rcTimeout, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot send HTTP request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("cannot read HTTP response: %w", err)
	}
	return string(body), nil
}
