package copilot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const runtimeLockName = ".paperlens-runtime.lock"

// homeName is the shared runtime's home under the runtime root. Only the
// extracted bundle and the runtime's own caches (cache) survive a restart;
// everything else in it, such as HOME caches and config, is removed.
const homeName = "home"

// pkgCacheName is the v0.5.0 CLI package cache, removed on upgrade.
const pkgCacheName = "pkg-cache"

// Prepare exclusively owns the dedicated runtime root before removing orphan
// state. It works without a runtime for keyword-only startup cleanup. In
// remote mode there is no local runtime state: Prepare only starts with AI
// off until the first reconciliation.
func (a *Agent) Prepare() error {
	if a.Remote != nil {
		a.prepareRemote()
		return nil
	}
	if !filepath.IsAbs(a.Root) || (a.Path != "" && !filepath.IsAbs(a.Path)) {
		return errors.New("absolute runtime paths required")
	}
	if a.owner != nil {
		return errors.New("runtime root is already owned by this agent")
	}
	if err := os.MkdirAll(a.Root, 0700); err != nil {
		return err
	}
	if err := os.Chmod(a.Root, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(a.Root, runtimeLockName), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return errors.New("runtime root is in use by another Paperlens process; choose a different PAPERLENS_RUNTIME_DIR")
	}
	a.owner = lock
	entries, err := os.ReadDir(a.Root)
	if err == nil {
		for _, entry := range entries {
			name := entry.Name()
			switch {
			case name == runtimeLockName:
				continue
			case name == homeName && entry.IsDir():
				err = sweepHome(filepath.Join(a.Root, homeName))
			case strings.HasPrefix(name, "search-") || (name == pkgCacheName && entry.IsDir()):
				if os.RemoveAll(filepath.Join(a.Root, name)) != nil {
					err = errors.New("cannot clean previous Copilot runtime state")
				}
			default:
				err = errors.New("runtime directory contains non-Paperlens files; choose an empty dedicated directory")
			}
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		return errors.Join(err, a.Close())
	}
	return nil
}

// sweepHome removes everything in the shared home except its cache.
func sweepHome(home string) error {
	entries, err := os.ReadDir(home)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == "cache" && entry.IsDir() {
			continue
		}
		if os.RemoveAll(filepath.Join(home, entry.Name())) != nil {
			return errors.New("cannot clean previous Copilot runtime state")
		}
	}
	return nil
}

// Warm loads the shared runtime at boot, extracting the bundle on first use,
// so the first search does not pay for it. In remote mode it connects and
// reconciles leftover sessions instead, in the background if that is slow.
func (a *Agent) Warm(ctx context.Context) error {
	if a.Remote != nil {
		return a.warmRemote(ctx)
	}
	_, err := a.Start(ctx)
	return err
}

// Close stops the shared runtime and releases runtime ownership after all
// sessions have finished. The lock file remains in place so competing
// processes always lock the same inode.
func (a *Agent) Close() error {
	stopErr := a.Stop()
	if a.owner == nil {
		return stopErr
	}
	file := a.owner
	a.owner = nil
	return errors.Join(stopErr, syscall.Flock(int(file.Fd()), syscall.LOCK_UN), file.Close())
}
