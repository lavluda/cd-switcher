// Package switcher orchestrates account switching: it gates on Claude Desktop
// being fully exited, snapshots the current account, swaps in the target
// account's snapshot, and relaunches the app. It is the single place that
// mutates the live Claude data directory.
package switcher

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lavluda/cd-switcher/internal/claude"
	"github.com/lavluda/cd-switcher/internal/profile"
)

// quitTimeout is how long we wait for Claude to fully exit before aborting.
const quitTimeout = 15 * time.Second

// AppController abstracts controlling the Claude Desktop process so the
// orchestration can be tested without quitting/launching the real app.
type AppController interface {
	Quit(timeout time.Duration) error
	QuitDefault(timeout time.Duration) error
	Launch() error
	LaunchAt(dataDir string) error
	QuitAt(dataDir string, timeout time.Duration) error
	RunningAt(dataDir string) (bool, error)
}

// realApp drives the actual Claude Desktop app via the claude package.
type realApp struct{}

func (realApp) Quit(timeout time.Duration) error        { return claude.Quit(timeout) }
func (realApp) QuitDefault(timeout time.Duration) error { return claude.QuitDefault(timeout) }
func (realApp) Launch() error                           { return claude.Launch() }
func (realApp) LaunchAt(dir string) error               { return claude.LaunchAt(dir) }
func (realApp) QuitAt(dir string, timeout time.Duration) error {
	return claude.QuitAt(dir, timeout)
}
func (realApp) RunningAt(dir string) (bool, error) { return claude.DataDirRunning(dir) }

// Switcher couples the profile store with the live Claude data dir.
type Switcher struct {
	store   *profile.Store
	liveDir string
	app     AppController

	// Recovered, when set, is called after an interrupted switch is undone,
	// with the folders that live data was moved to.
	Recovered func(dirs []string)
}

// New builds a Switcher, resolving the live Claude data directory. It returns
// claude.ErrNotInstalled if Desktop has never run on this machine.
func New(store *profile.Store) (*Switcher, error) {
	live, err := claude.DataDir()
	if err != nil {
		return nil, err
	}
	return newWith(store, live, realApp{}), nil
}

// newWith builds a Switcher with explicit dependencies (used by tests).
func newWith(store *profile.Store, liveDir string, app AppController) *Switcher {
	return &Switcher{store: store, liveDir: liveDir, app: app}
}

// LiveDir is the resolved Claude Desktop data directory.
func (s *Switcher) LiveDir() string { return s.liveDir }

// backupDir is a sibling of the live dir used for rollback during Restore.
func (s *Switcher) backupDir() string {
	return s.liveDir + ".cdswitch-backup"
}

// ensureQuit makes sure Claude is fully exited before any file mutation, and
// that an earlier mutation was not left half done.
func (s *Switcher) ensureQuit(cfg *profile.Config) error {
	if err := s.app.Quit(quitTimeout); err != nil {
		return fmt.Errorf("could not quit Claude Desktop: %w", err)
	}
	return s.Recover(cfg)
}

// beginSwap records on disk that the live dir is about to be replaced. The
// save that ends the swap also names the account the live dir then holds, so
// at every moment the config says whose data is there, or that it is unknown.
func (s *Switcher) beginSwap(cfg *profile.Config) error {
	// A backup left from an earlier swap must not be mistaken for this one's.
	for _, dir := range []string{s.backupDir(), profile.PartialBackup(s.backupDir())} {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("clear old backup: %w", err)
		}
	}
	cfg.Swapping = true
	if err := s.store.Save(cfg); err != nil {
		cfg.Swapping = false
		return fmt.Errorf("save config: %w", err)
	}
	return nil
}

// Recover undoes a swap that was cut off by a crash, from the backup every swap
// makes first. Without it the next switch would save the half-swapped live dir
// as the active account's login. Claude may have been used since, so what is in
// the way is moved aside, never deleted. It can be cut off and run again at any
// step. Claude must already be quit.
func (s *Switcher) Recover(cfg *profile.Config) error {
	if !cfg.Swapping {
		return nil
	}
	if err := s.undoSwap(cfg); err != nil {
		err = fmt.Errorf("undo an interrupted switch: %w", err)
		if len(cfg.SetAside) > 0 {
			err = fmt.Errorf("%w (so far, Claude's data was moved to %s)", err, strings.Join(cfg.SetAside, ", "))
		}
		return err
	}
	dirs := cfg.SetAside
	cfg.Swapping, cfg.SetAside = false, nil
	if err := s.store.Save(cfg); err != nil {
		cfg.Swapping, cfg.SetAside = true, dirs
		return fmt.Errorf("save config: %w", err)
	}
	if len(dirs) > 0 && s.Recovered != nil {
		s.Recovered(dirs)
	}
	return nil
}

func (s *Switcher) undoSwap(cfg *profile.Config) error {
	bak := s.backupDir()
	_, err := os.Stat(bak)
	whole := err == nil
	// With a whole backup, all that is in the live dir is from after it. A
	// partial one is still being made or already being put back: the rest of
	// the login is in the live dir, and only what was written over the missing
	// part has to go.
	inTheWay := func(name string) bool {
		if whole {
			return true
		}
		_, err := os.Lstat(filepath.Join(profile.PartialBackup(bak), name))
		return err == nil
	}

	aside, err := os.MkdirTemp(filepath.Dir(s.liveDir), filepath.Base(s.liveDir)+".recovered-"+time.Now().Format("20060102-150405")+"-*")
	if err != nil {
		return err
	}
	// Recorded before anything moves, so that a crash cannot hide the folder.
	before := slices.DeleteFunc(slices.Clone(cfg.SetAside), func(dir string) bool {
		err := os.Remove(dir) // only works on one that a crash left empty
		return err == nil || errors.Is(err, os.ErrNotExist)
	})
	cfg.SetAside = append(slices.Clone(before), aside)
	if err := s.store.Save(cfg); err != nil {
		cfg.SetAside = before
		_ = os.Remove(aside)
		return err
	}
	err = profile.MoveLive(s.liveDir, aside, inTheWay)
	if os.Remove(aside) == nil { // it is still empty
		cfg.SetAside = before
	}
	if err != nil {
		return err
	}
	if whole {
		return profile.RollbackLive(bak, s.liveDir)
	}
	return profile.ReturnPartial(bak, s.liveDir)
}

// KeepOldBackup renames a backup folder that a release without Config.Swapping
// left behind, so that nothing overwrites it, and returns the new name, or ""
// when there is none. Those releases also left it when all was well, so it says
// nothing about the live dir; but it may hold the only copy of a login.
func (s *Switcher) KeepOldBackup() (string, error) {
	old := s.liveDir + ".cdswitch-bak"
	if entries, _ := os.ReadDir(old); len(entries) == 0 {
		return "", nil
	}
	kept := s.liveDir + ".old-backup-" + time.Now().Format("20060102-150405")
	return kept, os.Rename(old, kept)
}

// CaptureActive snapshots the current live dir back into the active profile.
// It is a no-op when there is no active profile. Claude must already be quit.
func (s *Switcher) CaptureActive(cfg *profile.Config) error {
	active, ok := cfg.Active()
	if !ok {
		return nil
	}
	return profile.Capture(s.liveDir, s.store.ProfileDir(active.ID))
}

// CaptureAs snapshots the current live dir into a (new or existing) profile and
// records it as active. Quits Claude first. Used by first-run capture and the
// "Save this account" step of add-account.
func (s *Switcher) CaptureAs(cfg *profile.Config, p profile.Profile) error {
	if err := s.ensureQuit(cfg); err != nil {
		return err
	}
	if err := profile.Capture(s.liveDir, s.store.ProfileDir(p.ID)); err != nil {
		return fmt.Errorf("capture snapshot: %w", err)
	}

	if _, exists := cfg.Find(p.ID); !exists {
		cfg.Profiles = append(cfg.Profiles, p)
	}
	cfg.ActiveProfile = p.ID
	return s.store.Save(cfg)
}

// SwitchTo switches the live account to target: quit -> sync active back ->
// swap target in (with rollback on failure) -> relaunch. beforeLaunch, when not
// nil, runs once the switch is saved, so a failed relaunch cannot skip it.
func (s *Switcher) SwitchTo(cfg *profile.Config, targetID string, beforeLaunch func()) error {
	target, ok := cfg.Find(targetID)
	if !ok {
		return fmt.Errorf("unknown profile %q", targetID)
	}
	if cfg.ActiveProfile == targetID {
		// Already active; just make sure that holds and the app is up.
		if cfg.Swapping {
			if err := s.ensureQuit(cfg); err != nil {
				return err
			}
		}
		if beforeLaunch != nil {
			beforeLaunch()
		}
		return s.app.Launch()
	}

	if err := s.ensureQuit(cfg); err != nil {
		return err
	}

	// Preserve any new local state of the currently-active account.
	if err := s.CaptureActive(cfg); err != nil {
		return fmt.Errorf("sync active profile: %w", err)
	}

	// Swap target snapshot into the live dir, with backup for rollback.
	if err := s.swapIn(cfg, target.ID, func() { cfg.ActiveProfile = targetID }); err != nil {
		return err
	}

	if beforeLaunch != nil {
		beforeLaunch()
	}
	return s.app.Launch()
}

// swapIn puts the target snapshot into the live dir, or for "" leaves it signed
// out, then applies commit to cfg and saves it. A failure is rolled back; when even that fails, cfg stays
// marked as swapping so the next operation runs Recover.
func (s *Switcher) swapIn(cfg *profile.Config, targetID string, commit func()) error {
	if err := s.beginSwap(cfg); err != nil {
		return err
	}
	if rolledBack, err := s.restoreWithRollback(targetID); err != nil {
		if rolledBack {
			cfg.Swapping = false
			err = errors.Join(err, s.store.Save(cfg))
		}
		return err
	}
	before := *cfg
	commit()
	cfg.Swapping = false
	if err := s.store.Save(cfg); err != nil {
		*cfg = before // as on disk: still swapping, so this is undone later
		return fmt.Errorf("save config: %w", err)
	}
	// The switch is done; a backup that cannot be deleted now is cleared by
	// the next one.
	_ = os.RemoveAll(s.backupDir())
	return nil
}

// restoreWithRollback backs up the live dir, restores the target snapshot, and
// undoes the change from the backup if either fails partway through.
func (s *Switcher) restoreWithRollback(targetID string) (rolledBack bool, err error) {
	bak := s.backupDir()
	if err := profile.BackupLive(s.liveDir, bak); err != nil {
		if rbErr := profile.ReturnPartial(bak, s.liveDir); rbErr != nil {
			return false, fmt.Errorf("back up failed (%v) and undoing it failed (%v)", err, rbErr)
		}
		return true, fmt.Errorf("back up live dir: %w", err)
	}

	if targetID == "" {
		return true, nil
	}
	if err := profile.Restore(s.store.ProfileDir(targetID), s.liveDir); err != nil {
		// Best-effort rollback; surface the original error either way.
		if rbErr := profile.RollbackLive(bak, s.liveDir); rbErr != nil {
			return false, fmt.Errorf("restore failed (%v) and rollback failed (%v)", err, rbErr)
		}
		return true, fmt.Errorf("restore target profile (rolled back): %w", err)
	}
	return true, nil
}

// SetMode moves between one-window switching and side-by-side windows.
// Entering side-by-side quits the single window and saves its account first.
// Leaving it closes every side-by-side window and restores the active account
// into the normal Claude data directory.
func (s *Switcher) SetMode(cfg *profile.Config, mode string) error {
	if mode != profile.ModeSwitch && mode != profile.ModeParallel {
		return fmt.Errorf("unknown mode %q", mode)
	}
	current := cfg.Mode
	if current == "" {
		current = profile.ModeSwitch
	}
	if current == mode {
		return nil
	}
	if mode == profile.ModeParallel {
		if err := s.ensureQuit(cfg); err != nil {
			return err
		}
		if err := s.CaptureActive(cfg); err != nil {
			return fmt.Errorf("sync active profile: %w", err)
		}
		cfg.Mode = profile.ModeParallel
		return s.store.Save(cfg)
	}

	for _, p := range cfg.Profiles {
		_ = s.app.QuitAt(s.store.ProfileDir(p.ID), quitTimeout)
	}
	if err := s.ensureQuit(cfg); err != nil {
		return err
	}
	if active, ok := cfg.Active(); ok {
		if err := s.swapIn(cfg, active.ID, func() { cfg.Mode = profile.ModeSwitch }); err != nil {
			return err
		}
	} else {
		cfg.Mode = profile.ModeSwitch
		if err := s.store.Save(cfg); err != nil {
			return err
		}
	}
	return s.app.Launch()
}

// OpenParallel launches the account in its own window. Shared MCP and
// extension files are linked back to the live data directory first.
func (s *Switcher) OpenParallel(cfg *profile.Config, id string) error {
	if _, ok := cfg.Find(id); !ok {
		return fmt.Errorf("unknown profile %q", id)
	}
	dir := s.store.ProfileDir(id)
	if err := profile.LinkShared(s.liveDir, dir); err != nil {
		return fmt.Errorf("link shared config: %w", err)
	}
	if running, err := s.app.RunningAt(dir); err == nil && running {
		return nil
	}
	return s.app.LaunchAt(dir)
}

// CloseParallel quits the window that was started for one account.
func (s *Switcher) CloseParallel(id string) error {
	return s.app.QuitAt(s.store.ProfileDir(id), quitTimeout)
}

// PrepareCleanLogin quits Claude, snapshots the active account, clears the live
// dir to a logged-out state, then relaunches Claude so the user can sign into a
// new account. After they log in, the caller captures it via CaptureAs. Marks
// no profile active while the new login is pending. In side-by-side mode only
// the window that uses the normal data directory is quit.
func (s *Switcher) PrepareCleanLogin(cfg *profile.Config) error {
	// A fresh login uses the normal data directory. Side-by-side windows keep
	// their own directories, so they can stay open.
	if cfg.IsParallel() {
		if err := s.app.QuitDefault(quitTimeout); err != nil {
			return fmt.Errorf("could not quit Claude Desktop: %w", err)
		}
		if err := s.Recover(cfg); err != nil {
			return err
		}
		// The active account's data is its window's own directory; the live
		// one is a stale copy that must not replace it.
	} else {
		if err := s.ensureQuit(cfg); err != nil {
			return err
		}
		if err := s.CaptureActive(cfg); err != nil {
			return fmt.Errorf("sync active profile: %w", err)
		}
	}
	if err := s.swapIn(cfg, "", func() { cfg.ActiveProfile = "" }); err != nil {
		return err
	}
	return s.app.Launch()
}
