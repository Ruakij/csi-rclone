package rclone

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"k8s.io/klog/v2"
)

// orphanedDir, in the cache of a volume, holds the files rclone would delete or upload in part
// at its start. rclone leaves it alone.
const orphanedDir = "orphaned"

// pathSuffix ends the file beside a set aside one that holds the path it had below cache/vfs.
const pathSuffix = ".path"

// removeVolumeDir removes what is left of an unmounted volume. A cache with writes that were
// not uploaded stays with rclone.conf, so the next rclone of the volume uploads them.
func removeVolumeDir(id string) error {
	files, age := pendingWrites(volumeDir(id))
	if files == 0 {
		return os.RemoveAll(volumeDir(id))
	}
	warnKept(volumeDir(id), files, age)
	// Without marker the directory never expires, which is the safe way to fail
	if err := os.WriteFile(keptPath(id), []byte(id), 0600); err != nil {
		klog.Warningf("%s is not going to expire: %v", volumeDir(id), err)
		_ = os.Remove(keptPath(id))
	}
	return os.Remove(statePath(id))
}

// pendingWrites counts the files in the cache of the volume directory dir that may hold the
// only copy of a write, those marked dirty, without readable metadata or set aside, and how
// long the oldest of them is untouched. What cannot be read counts as pending: a killed
// rclone can leave the metadata of a write cut off.
func pendingWrites(dir string) (files int, age time.Duration) {
	cache := filepath.Join(dir, "cache")
	_ = filepath.WalkDir(cache, func(path string, entry fs.DirEntry, err error) error {
		if path == cache && errors.Is(err, fs.ErrNotExist) || err == nil && entry.IsDir() {
			return nil
		}
		if err == nil && !pendingFile(cache, path) {
			return nil
		}
		files++
		if entry != nil {
			if info, err := entry.Info(); err == nil {
				age = max(age, time.Since(info.ModTime()))
			}
		}
		return nil
	})
	return files, age
}

// pendingFile reports whether path in cache stands for a write that may not be uploaded.
func pendingFile(cache, path string) bool {
	rel, err := filepath.Rel(cache, path)
	if err != nil {
		return true
	}
	tree, file, _ := strings.Cut(rel, string(filepath.Separator))
	switch tree {
	case orphanedDir:
		return !strings.HasSuffix(path, pathSuffix)
	case "vfsMeta":
		dirty, err := metaDirty(path)
		return dirty || err != nil
	case "vfs":
		// The content of metadata that exists is read in vfsMeta
		_, err := os.Lstat(filepath.Join(cache, "vfsMeta", file))
		return err != nil
	}
	return false
}

// metaDirty reports whether the cached file of the metadata at path is not uploaded yet.
func metaDirty(path string) (bool, error) {
	meta, err := readMeta(path)
	return meta.Dirty, err
}

// cacheMeta is the metadata rclone keeps for a cached file.
type cacheMeta struct {
	ModTime, ATime time.Time
	Size           int64
	Rs             []struct{ Pos, Size int64 } // the parts of the file in the cache, sorted
	Fingerprint    string
	Dirty          bool
}

// readMeta decodes into all the fields rclone has, since rclone deletes the data if that
// fails.
func readMeta(path string) (meta cacheMeta, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return meta, err
	}
	err = json.NewDecoder(bytes.NewReader(data)).Decode(&meta)
	return meta, err
}

// uploadable reports whether rclone, at its start, keeps the cached file at data and, if it is
// dirty, uploads what was written to it.
//
// Before the upload rclone fetches the parts it lacks from the remote over the file. It saves
// which parts it has when it closes the file, and gives the file the ModTime of the metadata.
// Every later change moves that time, and a node crash can lose the end of the data but keep
// the time. So a dirty file is uploaded only if it has the size and the time of its metadata.
// Anything else could reach the remote cut short or as a mix of old and new content.
func uploadable(data, metaPath string) bool {
	meta, err := readMeta(metaPath)
	if err != nil || !meta.Dirty {
		return err == nil
	}
	fi, err := os.Lstat(data)
	return err == nil && fi.Size() == meta.Size && fi.ModTime().Equal(meta.ModTime)
}

// setAside moves the cached files that rclone would delete or upload in part at its start out
// of its way. Nothing uploads them.
func setAside(dir string) error {
	cache := filepath.Join(dir, "cache")
	data := filepath.Join(cache, "vfs")
	target, moved := "", 0
	err := filepath.WalkDir(data, func(path string, entry fs.DirEntry, err error) error {
		if path == data && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(data, path)
		if err != nil {
			return err
		}
		if uploadable(path, filepath.Join(cache, "vfsMeta", rel)) {
			return nil
		}
		if target == "" {
			root := filepath.Join(cache, orphanedDir)
			if err := os.MkdirAll(root, 0700); err != nil {
				return err
			}
			// One directory per start, so that no file set aside earlier is replaced
			if target, err = os.MkdirTemp(root, time.Now().UTC().Format("20060102T150405Z-")); err != nil {
				return err
			}
		}
		// A short name, since rel below target could be longer than a path may be
		to := filepath.Join(target, strconv.Itoa(moved+1))
		// Written first, so that no file is moved without its path being known
		if err := os.WriteFile(to+pathSuffix, []byte(rel+"\n"), 0600); err != nil {
			return err
		}
		if err := os.Rename(path, to); err != nil {
			return err
		}
		moved++
		return nil
	})
	if moved > 0 {
		klog.Warningf("%d cached files are not uploaded, since rclone had not closed them or their metadata "+
			"is unreadable, moved to %s. They may be incomplete, with NUL bytes where rclone had not fetched the data, or only copies of what was read: "+
			"compare each with the remote file before copying anything", moved, target)
	}
	return err
}
