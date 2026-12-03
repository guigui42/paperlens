package copilot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/microsoft/copilot-sdk/go/v2/embeddedcli"
)

const runtimeLockName = ".paperlens-runtime.lock"

// pkgCacheName holds only the CLI's own unpacked, version-pinned package
// (COPILOT_PKG_CACHE_HOME). Sessions, credentials and transcripts stay in
// per-search directories that are deleted after every search.
const pkgCacheName = "pkg-cache"

// homeName is the shared runtime's COPILOT_HOME under the runtime root. Only
// its extracted bundle (cache) and the runtime's operation locks survive a
// restart; any session state is an orphan and is removed.
const homeName = "home"

var homeKeep = map[string]bool{"cache": true}

const operationLocks = ".session-operation-locks"

// Prepare exclusively owns the dedicated runtime root before removing orphan
// state. It also works without a CLI path for keyword-only startup cleanup.
func (a *Agent) Prepare() error {
	if !filepath.IsAbs(a.Root) || (a.Path != "" && !filepath.IsAbs(a.Path)) {
		return errors.New("absolute CLI and dedicated runtime paths required")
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
			if entry.Name() == runtimeLockName || (entry.Name() == pkgCacheName && entry.IsDir()) {
				continue
			}
			if entry.Name() == homeName && entry.IsDir() {
				if sweepErr := sweepHome(filepath.Join(a.Root, homeName)); sweepErr != nil {
					err = sweepErr
					break
				}
				continue
			}
			if !strings.HasPrefix(entry.Name(), "search-") {
				err = errors.New("runtime directory contains non-Paperlens files; choose an empty dedicated directory")
				break
			}
			if removeErr := os.RemoveAll(filepath.Join(a.Root, entry.Name())); removeErr != nil {
				err = errors.New("cannot clean previous Copilot runtime state")
				break
			}
		}
	}
	if err != nil {
		return errors.Join(err, a.Close())
	}
	return nil
}

// sweepHome removes everything in the shared home except the extracted bundle
// and, inside session-state, the runtime's own operation locks.
func sweepHome(home string) error {
	entries, err := os.ReadDir(home)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(home, entry.Name())
		if homeKeep[entry.Name()] {
			continue
		}
		if entry.Name() == "session-state" && entry.IsDir() {
			states, err := os.ReadDir(path)
			if err != nil {
				return err
			}
			for _, state := range states {
				if state.Name() != operationLocks {
					if err := os.RemoveAll(filepath.Join(path, state.Name())); err != nil {
						return errors.New("cannot clean previous Copilot session state")
					}
				}
			}
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return errors.New("cannot clean previous Copilot runtime state")
		}
	}
	return nil
}

// Warm loads the shared runtime at boot, extracting the bundle on first use,
// so the first search does not pay for it. A spawned agent with an external
// CLI unpacks that CLI's package into the shared cache instead.
func (a *Agent) Warm(ctx context.Context) error {
	if a.owner == nil {
		return errors.New("prepared runtime required")
	}
	if !a.Spawned {
		_, err := a.Start(ctx)
		return err
	}
	if err := a.processEnv(); err != nil {
		return err
	}
	if a.Path == "" {
		if embeddedcli.Path() == "" {
			return errors.New("bundled Copilot runtime unavailable")
		}
		return nil
	}
	if !filepath.IsAbs(a.Path) {
		return errors.New("absolute CLI path required")
	}
	dir, err := os.MkdirTemp(a.Root, "search-warm-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, a.Path, "--version")
	cmd.Env = a.env(dir)
	cmd.Dir = dir
	return cmd.Run()
}

// Close stops the shared runtime and releases runtime ownership after all
// sessions have finished. The lock
// file remains in place so competing processes always lock the same inode.
func (a *Agent) Close() error {
	stopErr := a.Stop()
	if a.owner == nil {
		return stopErr
	}
	file := a.owner
	a.owner = nil
	return errors.Join(stopErr, syscall.Flock(int(file.Fd()), syscall.LOCK_UN), file.Close())
}
