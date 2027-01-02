package hostrunner

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// JITWorkFolder keeps the default relative path unless a dedicated directory
// was configured. The Actions runner resolves absolute paths as supplied.
func (b *Backend) JITWorkFolder(name string) string {
	if name == "" {
		name = "_work"
	}
	if b.opt.WorkspaceDir == "" {
		return name
	}
	return filepath.Join(b.opt.WorkspaceDir, name)
}

func (b *Backend) resetWorkspace(name string) error {
	dir := b.opt.WorkspaceDir
	if !filepath.IsAbs(dir) || !ValidWorkFolder(name) {
		return fmt.Errorf("invalid host workspace %q under %q", name, dir)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	err := os.Mkdir(dir, 0700)
	created := err == nil
	if !created && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("expected dedicated workspace directory at %q", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// Never adopt an existing tree just because it contains a matching work folder.
	const marker = ".multirunner-owner"
	owner := fmt.Sprintf("%x", sha256.Sum256([]byte(b.opt.Pool+"\x00"+b.opt.RunnerDir+"\x00"+b.opt.StateDir)))
	if created {
		return root.WriteFile(marker, []byte(owner), 0600)
	}
	data, err := root.ReadFile(marker)
	if err != nil || string(data) != owner {
		return fmt.Errorf("workspace directory %q is not owned by pool %q", dir, b.opt.Pool)
	}
	if b.opt.KeepWorkspace {
		return nil
	}
	// Keep removal anchored to the open directory even if its path changes.
	for attempt := 0; attempt < 5; attempt++ {
		if err = root.RemoveAll(name); err == nil {
			return nil
		}
		if attempt < 4 {
			time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
		}
	}
	return fmt.Errorf("remove workspace %q: %w", name, err)
}
