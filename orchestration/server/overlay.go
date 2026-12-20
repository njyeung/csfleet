package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// steamUID is the uid/gid the cs2 image's container process runs as (the
// unprivileged "steam" user); it must match provision.steamUID. The container
// writes into the merged overlay as this user, so the upperdir that receives
// copy-up writes has to be owned by it — otherwise, with a root orchestrator
// (the common server case), every write from the server EACCESes.
const steamUID = 1000

type overlayDirs struct {
	instanceDir string
	upper       string
	work        string
	merged      string
}

func newOverlay(repoRoot, serverName string) overlayDirs {
	dir := filepath.Join(repoRoot, "instances", serverName)
	return overlayDirs{
		instanceDir: dir,
		upper:       filepath.Join(dir, "upper"),
		work:        filepath.Join(dir, "work"),
		merged:      filepath.Join(dir, "merged"),
	}
}

func (ov overlayDirs) mount(lowerdir string) error {
	for _, d := range []string{ov.upper, ov.work, ov.merged} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", d, err)
		}
	}
	// When the orchestrator runs as root the dirs are root-owned; hand the
	// upperdir (and its work companion) to the steam user so the container's
	// copy-up writes succeed. A non-root orchestrator already owns them.
	if os.Geteuid() == 0 {
		for _, d := range []string{ov.upper, ov.work} {
			if err := os.Chown(d, steamUID, steamUID); err != nil {
				return fmt.Errorf("chown %s: %w", d, err)
			}
		}
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", lowerdir, ov.upper, ov.work)
	if err := syscall.Mount("overlay", ov.merged, "overlay", 0, opts); err != nil {
		return fmt.Errorf("mount overlay at %s: %w", ov.merged, err)
	}
	return nil
}

// chownUpper hands every root-written entry in the upperdir — plugin files and
// configs the orchestrator applied through the merged view — to the steam
// user, so the server can create and rewrite files under them (e.g. a CSS
// plugin generating its default config). Ownership is changed through the
// merged view, the supported way to modify an overlay while it is mounted;
// for entries already in the upperdir that copies nothing up from base/.
func (ov overlayDirs) chownUpper() error {
	if os.Geteuid() != 0 {
		return nil
	}
	return filepath.WalkDir(ov.upper, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == steamUID && st.Gid == steamUID {
			return nil
		}
		rel, err := filepath.Rel(ov.upper, path)
		if err != nil {
			return err
		}
		// Whiteouts (deleted base files) have no merged counterpart.
		err = os.Lchown(filepath.Join(ov.merged, rel), steamUID, steamUID)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
}

func (ov overlayDirs) unmount() error {
	if err := syscall.Unmount(ov.merged, 0); err != nil {
		return fmt.Errorf("unmount %s: %w", ov.merged, err)
	}
	return os.RemoveAll(ov.instanceDir)
}
