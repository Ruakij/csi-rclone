package rclone

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/Ruakij/go-csi-fuse-supervisor/pkg/fusemount"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

// ReuseMounts lets an ephemeral volume reuse the running rclone mount of another ephemeral volume
// with the same rclone arguments. Persistent volumes always have a mount of their own.
var ReuseMounts = true

const ephemeralContextKey = "csi.storage.k8s.io/ephemeral"

type nodeServer struct {
	csi.UnimplementedNodeServer
	Driver *Driver
	*mounts
}

func (ns *nodeServer) NodeGetInfo(_ context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: ns.Driver.nodeID}, nil
}

func (ns *nodeServer) NodeGetCapabilities(_ context.Context, _ *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: []*csi.NodeServiceCapability{{
			Type: &csi.NodeServiceCapability_Rpc{
				Rpc: &csi.NodeServiceCapability_RPC{Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME},
			},
		}},
	}, nil
}

func (ns *nodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	volumeID, stagingPath := req.GetVolumeId(), req.GetStagingTargetPath()
	klog.V(4).Infof("NodeStageVolume: volume %s, staging path %s", volumeID, stagingPath)
	if volumeID == "" || stagingPath == "" || req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "volume ID, staging target path and volume capability are required")
	}
	// Staged already: a mount that is not live is the reason to stage again
	if st, ok := ns.lockMountOf(stagingPath); ok {
		defer ns.sup.Unlock(st.VolumeID)
		if err := ns.ensureLive(ctx, &st); err != nil {
			return nil, err
		}
		return &csi.NodeStageVolumeResponse{}, nil
	}

	// Load default connection settings from secret
	secret, _ := getSecret(ctx, "rclone-secret")

	a, err := extractFlags(req.GetVolumeContext(), secret)
	if err != nil {
		klog.Warningf("storage parameter error: %s", err)
		return nil, err
	}
	a.readOnly = isReadOnly(req.GetVolumeCapability())

	// Rclone is mounted at the staging path, where tools such as csi-mount-healer look for it
	// and kubelet refuses to unstage while the mount is also elsewhere. A mount of its own, since
	// the staging path is the mount point.
	ns.sup.Lock(volumeID)
	defer ns.sup.Unlock(volumeID)
	// Reconcile takes a missing staging path for an unstaged volume. MkdirAll fails on the dead
	// mount of an rclone that exited, which only then is detached: a live mount is a concurrent stage.
	if err := os.MkdirAll(stagingPath, 0750); err != nil {
		if err := ns.detach(stagingPath); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		if err := os.MkdirAll(stagingPath, 0750); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	if _, err := ns.acquire(ctx, volumeID, a, stagingPath, stagingPath); err != nil {
		return nil, err
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

func (ns *nodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	volumeID, stagingPath := req.GetVolumeId(), req.GetStagingTargetPath()
	klog.V(4).Infof("NodeUnstageVolume: volume %s, staging path %s", volumeID, stagingPath)
	if volumeID == "" || stagingPath == "" {
		return nil, status.Error(codes.InvalidArgument, "volume ID and staging target path are required")
	}

	st, ok := ns.lockMountOf(stagingPath)
	if !ok {
		return &csi.NodeUnstageVolumeResponse{}, nil
	}
	defer ns.sup.Unlock(st.VolumeID)
	if err := ns.release(ctx, st, stagingPath); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &csi.NodeUnstageVolumeResponse{}, nil
}

type rcloneArgs struct {
	remote, remotePath, configData string
	flags                          map[string]string
	readOnly                       bool
	// configRemote tells that remote is a section of configData, not a backend type.
	// It follows from the fields above, so mountID leaves it out.
	configRemote bool
}

// mountID names the rclone mount of an ephemeral volume. With ReuseMounts, volumes with
// the same arguments, credentials included, get the same mount.
func mountID(volumeID string, a rcloneArgs) string {
	if !ReuseMounts {
		return volumeID
	}
	// Cannot fail for these types, and sorts map keys, so equal arguments give equal IDs
	data, _ := json.Marshal([]any{a.remote, a.remotePath, a.configData, a.flags, a.readOnly})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// acquire adds user to the rclone mount id, mounting it at mountPoint unless it is live.
// The caller holds the lock on id.
func (m *mounts) acquire(ctx context.Context, id string, a rcloneArgs, mountPoint, user string) (volumeState, error) {
	st, err := loadState(id)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := m.mountRclone(ctx, id, a, mountPoint); err != nil {
			return st, err
		}
		if st, err = loadState(id); err != nil {
			return st, status.Error(codes.Internal, err.Error())
		}
	case err != nil:
		return st, status.Error(codes.Internal, err.Error())
	default:
		if err := m.ensureLive(ctx, &st); err != nil {
			return st, err
		}
	}
	if st.Users == nil {
		st.Users = map[string]struct{}{}
	}
	st.Users[user] = struct{}{}
	if err := saveState(st); err != nil {
		return st, status.Error(codes.Internal, err.Error())
	}
	return st, nil
}

// ensureLive remounts st unless it is live, and saves the state of the new rclone. A mount of an
// rclone that still runs is never replaced, see check. The caller holds the lock.
func (m *mounts) ensureLive(ctx context.Context, st *volumeState) error {
	s, err := m.check(*st)
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	if s == fusemount.Live {
		return nil
	}
	klog.Infof("rclone for volume %s is not running, remounting %s", st.VolumeID, st.StagingPath)
	if err := m.remount(ctx, st); err != nil {
		if _, ok := status.FromError(err); ok {
			return err
		}
		return status.Error(codes.Internal, err.Error())
	}
	st.Mounted = true
	if err := saveState(*st); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return nil
}

func (m *mounts) mountRclone(ctx context.Context, id string, a rcloneArgs, mountPoint string) error {
	// A dead FUSE mount from an rclone that exited
	if err := m.detach(mountPoint); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	e := m.mount(ctx, id, mountPoint, a)
	if e == nil {
		return nil
	}
	if _, ok := status.FromError(e); ok {
		return e
	}
	if os.IsPermission(e) {
		return status.Error(codes.PermissionDenied, e.Error())
	}
	if strings.Contains(e.Error(), "invalid argument") {
		return status.Error(codes.InvalidArgument, e.Error())
	}
	return status.Error(codes.Internal, e.Error())
}

// release removes user from the mount, and unmounts it once it has none. The caller holds the lock.
func (m *mounts) release(ctx context.Context, st volumeState, user string) error {
	delete(st.Users, user)
	if len(st.Users) > 0 {
		return saveState(st)
	}
	return m.unmount(ctx, st.VolumeID, st.StagingPath)
}

// unmount drains uploads, unmounts rclone and removes its state. The caller holds the lock.
func (m *mounts) unmount(ctx context.Context, id, mountPoint string) error {
	waitForUploads(id)
	if err := m.detach(mountPoint); err != nil {
		return err
	}
	m.stopScope(ctx, id)
	// Fails if still mounted, so RemoveAll cannot delete files on the remote. A staging path
	// is kubelet's to remove.
	if mountPoint == mountPath(id) {
		if err := os.Remove(mountPoint); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return removeVolumeDir(id)
}

// ephemeralArgs builds the rclone arguments of an ephemeral volume. Pod creators define
// these, so rclone-secret is not applied: its credentials would let them mount any path.
// Credentials come from configData, volumeAttributes or nodePublishSecretRef.
func ephemeralArgs(req *csi.NodePublishVolumeRequest) (rcloneArgs, error) {
	var secret *v1.Secret
	if len(req.GetSecrets()) > 0 {
		secret = &v1.Secret{Data: map[string][]byte{}}
		for k, v := range req.GetSecrets() {
			secret.Data[k] = []byte(v)
		}
	}
	a, err := extractFlags(req.GetVolumeContext(), secret)
	a.readOnly = isReadOnly(req.GetVolumeCapability())
	return a, err
}

func (ns *nodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	volumeID, stagingPath, targetPath := req.GetVolumeId(), req.GetStagingTargetPath(), req.GetTargetPath()
	klog.V(4).Infof("NodePublishVolume: volume %s, target %s, readonly %v", volumeID, targetPath, req.GetReadonly())
	if volumeID == "" || targetPath == "" || req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "volume ID, target path and volume capability are required")
	}

	var st volumeState
	if stagingPath == "" {
		// Kubelet does not stage ephemeral volumes, so the target is the mount's user
		if req.GetVolumeContext()[ephemeralContextKey] != "true" {
			return nil, status.Error(codes.InvalidArgument, "staging target path is required")
		}
		a, err := ephemeralArgs(req)
		if err != nil {
			klog.Warningf("storage parameter error: %s", err)
			return nil, err
		}
		id := mountID(volumeID, a)
		ns.sup.Lock(id)
		defer ns.sup.Unlock(id)
		if st, err = ns.acquire(ctx, id, a, mountPath(id), targetPath); err != nil {
			return nil, err
		}
	} else {
		var ok bool
		if st, ok = ns.lockMountOf(stagingPath); !ok {
			return nil, status.Errorf(codes.FailedPrecondition, "volume %s is not staged at %s", volumeID, stagingPath)
		}
		defer ns.sup.Unlock(st.VolumeID)
	}

	if !ns.live(st.StagingPath) {
		return nil, status.Errorf(codes.FailedPrecondition, "volume %s is not mounted at %s, or does not answer", volumeID, st.StagingPath)
	}
	// Recorded before binding, so a crash in between leaves the target to be unpublished
	readOnly := req.GetReadonly() || isReadOnly(req.GetVolumeCapability())
	if st.Targets == nil {
		st.Targets = map[string]bool{}
	}
	st.Targets[targetPath] = readOnly
	if err := saveState(st); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if ns.live(targetPath) {
		return &csi.NodePublishVolumeResponse{}, nil
	}
	if err := ns.detach(targetPath); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	if err := os.MkdirAll(targetPath, 0750); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := fusemount.Bind(st.StagingPath, targetPath, readOnly); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &csi.NodePublishVolumeResponse{}, nil
}

func (ns *nodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	volumeID, targetPath := req.GetVolumeId(), req.GetTargetPath()
	klog.V(4).Infof("NodeUnpublishVolume: volume %s, target %s", volumeID, targetPath)
	if volumeID == "" || targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "volume ID and target path are required")
	}

	st, ok := ns.lockMountOf(targetPath)
	if ok {
		defer ns.sup.Unlock(st.VolumeID)
	}
	if err := ns.detach(targetPath); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := os.Remove(targetPath); err != nil && !os.IsNotExist(err) {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !ok {
		return &csi.NodeUnpublishVolumeResponse{}, nil
	}

	delete(st.Targets, targetPath)
	var err error
	if _, user := st.Users[targetPath]; user {
		err = ns.release(ctx, st, targetPath)
	} else {
		err = saveState(st)
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// isReadOnly reports whether the volume is read-only for every pod, so rclone itself mounts it read-only.
func isReadOnly(capability *csi.VolumeCapability) bool {
	readOnly := false
	switch capability.GetAccessMode().GetMode() {
	case csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY, csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY:
		readOnly = true
	}
	for _, flag := range capability.GetMount().GetMountFlags() {
		if flag == "ro" {
			readOnly = true
		} else {
			klog.Warningf("ignoring unsupported mount option %q, use volumeAttributes for rclone flags", flag)
		}
	}
	return readOnly
}

func extractFlags(volumeContext map[string]string, secret *v1.Secret) (rcloneArgs, error) {

	// Empty argument list
	flags := make(map[string]string)

	// Secret values are default, gets merged and overriden by corresponding PV values
	if secret != nil && secret.Data != nil && len(secret.Data) > 0 {

		// Needs byte to string casting for map values
		for k, v := range secret.Data {
			flags[k] = string(v)
		}
	} else {
		klog.V(4).Infof("No csi-rclone connection defaults secret found.")
	}

	for k, v := range volumeContext {
		// Keys Kubernetes adds, like storage.kubernetes.io/csiProvisionerIdentity
		if !strings.Contains(k, "/") {
			flags[k] = v
		}
	}

	if e := validateFlags(flags); e != nil {
		return rcloneArgs{}, e
	}

	remote := flags["remote"]
	remotePath := flags["remotePath"]

	if remotePathSuffix, ok := flags["remotePathSuffix"]; ok {
		remotePath += remotePathSuffix
		delete(flags, "remotePathSuffix")
	}

	configData, ok := flags["configData"]
	if ok {
		delete(flags, "configData")
	}

	delete(flags, "remote")
	delete(flags, "remotePath")

	configRemote, e := validateOptions(remote, configData, flags)
	if e != nil {
		return rcloneArgs{}, e
	}

	return rcloneArgs{remote: remote, remotePath: remotePath, configData: configData, flags: flags, configRemote: configRemote}, nil
}

func validateFlags(flags map[string]string) error {
	if _, ok := flags["remote"]; !ok {
		return status.Errorf(codes.InvalidArgument, "missing volume context value: remote")
	}
	if _, ok := flags["remotePath"]; !ok {
		return status.Errorf(codes.InvalidArgument, "missing volume context value: remotePath")
	}
	return nil
}

func getSecret(ctx context.Context, secretName string) (*v1.Secret, error) {
	clientset, e := GetK8sClient()
	if e != nil {
		return nil, status.Errorf(codes.Internal, "can not create kubernetes client: %s", e)
	}

	kubeconfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{},
	)

	namespace, _, err := kubeconfig.Namespace()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "can't get current namespace for secret %s: %s", secretName, err)
	}

	klog.V(4).Infof("Loading csi-rclone connection defaults from secret %s/%s", namespace, secretName)

	secret, e := clientset.CoreV1().
		Secrets(namespace).
		Get(ctx, secretName, metav1.GetOptions{})

	if e != nil {
		return nil, status.Errorf(codes.Internal, "can't load csi-rclone settings from secret %s: %s", secretName, e)
	}

	return secret, nil
}

func flagToEnvName(flag string) string {
	// To find the name of the environment variable, first, take the long option name, strip the leading --, change - to _, make upper case and prepend RCLONE_.
	flag = strings.TrimPrefix(flag, "--") // we dont pass prefixed args, but strictly this is the algorithm
	flag = strings.ReplaceAll(flag, "-", "_")
	flag = strings.ToUpper(flag)
	return fmt.Sprintf("RCLONE_%s", flag)
}
