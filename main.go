// Command cd-switcher is a menu-bar / system-tray app that switches the logged-in
// account of Claude Desktop. Switch mode snapshots each account and swaps one
// live window. Side-by-side mode opens each account in its own window.
//
// The UI is built on Fyne: a single event loop owns both the system-tray menu
// and any windows (e.g. Settings). Account operations run on one worker
// goroutine so file mutations never overlap and the UI thread never blocks.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	fyneapp "fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/driver/desktop"
	"github.com/ncruces/zenity"

	"github.com/lavluda/cd-switcher/internal/agents"
	"github.com/lavluda/cd-switcher/internal/cfgfile"
	"github.com/lavluda/cd-switcher/internal/claude"
	"github.com/lavluda/cd-switcher/internal/clicreds"
	"github.com/lavluda/cd-switcher/internal/deeplink"
	"github.com/lavluda/cd-switcher/internal/dockicon"
	"github.com/lavluda/cd-switcher/internal/fslock"
	"github.com/lavluda/cd-switcher/internal/hotkey"
	"github.com/lavluda/cd-switcher/internal/icon"
	"github.com/lavluda/cd-switcher/internal/login"
	"github.com/lavluda/cd-switcher/internal/profile"
	"github.com/lavluda/cd-switcher/internal/ratelimits"
	"github.com/lavluda/cd-switcher/internal/secret"
	"github.com/lavluda/cd-switcher/internal/selfupdate"
	"github.com/lavluda/cd-switcher/internal/switcher"
	"github.com/lavluda/cd-switcher/internal/uitheme"
	"github.com/lavluda/cd-switcher/internal/updatecheck"
	"github.com/lavluda/cd-switcher/internal/urlevent"
	"github.com/lavluda/cd-switcher/internal/usage"
)

// version is set at build time via -ldflags "-X main.version=vX.Y.Z" (the
// release workflow does this for every published binary). A plain "go build"
// leaves it at "dev", which the tray shows as-is without ever claiming
// to be behind the latest release.
var version = "dev"

type app struct {
	mu    sync.Mutex // guards cfg / pendingLogin / busy
	store *profile.Store
	sw    *switcher.Switcher
	cfg   *profile.Config

	// ops carries account operations to the single worker goroutine. Capacity 1
	// means at most one operation can be queued behind the running one; further
	// clicks while busy are coalesced (dropped) rather than stacked.
	ops chan func() error

	// instance is the lock that keeps a second CD-Switcher from starting.
	instance *fslock.FileLock

	// refreshes counts token refreshes under way on saved accounts. Added to
	// with mu held; an operation waits for them before it touches files.
	refreshes sync.WaitGroup

	pendingLogin bool
	// loginFrom is the account that was active before Add account, so Cancel
	// can switch back to it. Empty after a restart; Cancel then picks the first.
	loginFrom string
	// trayMenuKey is the labels of the right-click menu last set, so an
	// unchanged menu is not rebuilt (that would close it while open).
	trayMenuKey string
	// agentSessions is the agent inbox, newest reading from the hooks.
	agentSessions []agents.Session
	busy          bool // an operation is in progress (drives the status row)

	// updateChecking marks a GitHub release check in flight, so the Updates
	// tab's button can show "Checking…" and a second click (or the daily
	// background loop firing mid-check) is a no-op instead of overlapping
	// requests racing to write a.cfg.
	updateChecking bool

	fyneApp fyne.App
	desk    desktop.App
	menu    *fyne.Menu
	// panelWin is the menu-bar panel. panelOpen tracks it where the OS
	// cannot report visibility; on macOS visibility is read from the window.
	panelWin  fyne.Window
	panelOpen bool
	// noTray is set when no tray host can show the icon (Linux without a
	// StatusNotifierWatcher). The panel then opens at start and closing it quits.
	noTray bool
	// trayTapAt is the last tray tap, used to drop the duplicate tap one click can send.
	trayTapAt time.Time
	// usage is the Usage page's log scanner and filter choices.
	usage usageState

	normalIcon fyne.Resource
	spin       []fyne.Resource // spinner animation frames

	// restIcon is the tray icon to show whenever the spinner is not running:
	// normalIcon, or (with Show Multiple Profiles on) the composite swatch
	// strip. Only ever set from buildAndSetMenu, which always runs on the UI
	// thread, and read by runIconAnim's own stop handler on that same thread.
	restIcon    fyne.Resource
	restIconKey string
	gaugeIcons  map[int]fyne.Resource

	// animMu guards animCount/animStop. Account operations and background
	// stats syncs can both want the spinner at once; a refcount keeps a
	// single ticker running for as long as any of them is active, instead of
	// racing multiple tickers over SetSystemTrayIcon.
	animMu    sync.Mutex
	animCount int
	animStop  chan struct{}

	usageClient *usage.Client

	// updating is set while an in-place update downloads, so a second click
	// on the menu row doesn't start another.
	updating atomic.Bool

	// statsRefreshing drops a "Refresh usage" click while a fetch is running.
	statsRefreshing atomic.Bool

	// statsMu guards statsCache. It is deliberately separate from mu: usage
	// fetches make network calls and must never be held up by (or hold up)
	// the file-mutation lock.
	statsMu    sync.Mutex
	statsCache map[string]statEntry

	// alertMu guards alerted. A limit notification fires once per account,
	// window, and reset time, then stays quiet until usage drops back under
	// the threshold.
	alertMu sync.Mutex
	alerted map[alertKey]struct{}

	// codexCache, copilot and antigravity hold the other tools' quotas, under statsMu.
	codexCache  map[string]codexEntry
	copilot     copilotEntry
	antigravity antigravityEntry

	// parallelRunning caches the active side-by-side profile IDs, updated by watchParallelWindows and operations.
	parallelMu      sync.Mutex
	parallelRunning map[string]bool

	// codexLoginRunning is set while a `codex login` waits in the browser.
	codexLoginRunning atomic.Bool
}

type alertKey struct {
	id, window string
	resetUnix  int64
}

var a = &app{}

// statEntry is one profile's last-known usage stats. A failed refresh only
// overwrites err, so the UI can keep showing a stale-but-real value instead
// of blanking out.
type statEntry struct {
	stats     usage.Stats
	plan      string
	tier      string
	fetchedAt time.Time // zero => never succeeded => render "—"
	err       error     // last attempt's outcome; nil if it succeeded
	// fromClaudeCode marks session and weekly figures that came from Claude
	// Code's statusline rather than the usage API.
	fromClaudeCode bool
	// email is the account's address as Claude Code last reported it.
	email string
	// cached on-disk history and daily summaries to avoid reading disk on the UI thread
	history       []usage.Sample
	historyLoaded bool
	daily         usage.Daily
	dailyLoaded   bool
}

func main() {
	// Claude Code runs this binary as its statusline command; that must stay
	// fast and must not start the UI.
	if len(os.Args) > 1 && os.Args[1] == ratelimits.Arg {
		if store, err := profile.NewStore(); err == nil {
			ratelimits.RunHook(store.Root(), os.Stdin, os.Stdout)
		}
		return
	}
	// Claude Code, Codex, Cursor and OpenCode run it as a hook on agent events; same rules.
	if len(os.Args) > 2 && os.Args[1] == agents.Arg {
		if store, err := profile.NewStore(); err == nil {
			agents.RunHook(store.Root(), os.Args[2], os.Stdin)
		}
		return
	}
	// On Linux and Windows a clicked link starts a new process; hand it to
	// the running app instead of opening a second tray.
	if link := linkArg(); link != "" {
		if store, err := profile.NewStore(); err == nil && urlevent.Forward(store.Root(), link) {
			return
		}
	}
	// A unique ID gives Fyne a Preferences store; New() logs an error without one.
	a.fyneApp = fyneapp.NewWithID("com.lavluda.cd-switcher")
	initInboxNotifications()
	// Restyles Fyne surfaces. Zenity dialogs stay native OS chrome.
	a.fyneApp.Settings().SetTheme(uitheme.New())

	desk, ok := a.fyneApp.(desktop.App)
	if !ok {
		fatalDialog("System tray is not supported on this platform.")
	}
	a.desk = desk

	a.noTray = !trayHostAvailable()
	a.setup()
	if a.noTray {
		log.Printf("no system tray host (org.kde.StatusNotifierWatcher); opening the panel as a window")
		a.fyneApp.Lifecycle().SetOnStarted(a.onTrayTap)
	}
	// Menu-bar-only app: no Dock icon. Must run right before Run(): Fyne's
	// GLFW/Cocoa init sets the activation policy to Regular itself — "in
	// case we are unbundled, make us a proper UI application" — so hiding it
	// has to happen after that init, not before. The release .app bundle
	// also sets LSUIElement in Info.plist, but a plain dev binary has no
	// bundle for that to live in.
	dockicon.Hide()
	a.fyneApp.Run()
}

// setup runs on the main goroutine before the event loop starts. Non-UI state
// is initialized here; the initial menu is built directly (allowed pre-Run).
func (a *app) setup() {
	store, err := profile.NewStore()
	if err != nil {
		fatalDialog("Could not open switcher config: " + err.Error())
	}
	a.store = store
	initLog(store.Root())
	if err := a.lockInstance(); err != nil {
		fatalDialog(err.Error())
	}
	cfgfile.OwnDir = store.Root()
	cfgfile.BackupDir = filepath.Join(store.Root(), "backups", "first-write")
	clicreds.StoreDir = store.Root()

	a.normalIcon = fyne.NewStaticResource("cd-switcher", icon.Data())
	a.restIcon = a.normalIcon
	a.spin = spinnerResources()
	a.fyneApp.SetIcon(a.normalIcon)
	a.desk.SetSystemTrayIcon(a.normalIcon)

	// Single worker drains the ops queue so menu callbacks never block the UI.
	a.ops = make(chan func() error, 1)
	go a.opWorker()

	a.cfg, err = store.Load()
	if err != nil {
		fatalDialog("Could not read config: " + err.Error())
	}

	if err := a.openSwitcher(); err != nil {
		// Claude not installed yet: keep running but warn.
		notifyErr("Claude Desktop not found", err)
	} else {
		running, err := claude.IsRunning()
		a.recoverAtStart(running || err != nil)
	}
	// No active profile with profiles saved means the app quit between "Add
	// account" and "Save this account": offer the save again instead of an
	// "Add account" that would wipe the fresh login.
	a.pendingLogin = a.cfg.ActiveProfile == "" && len(a.cfg.Profiles) > 0
	if a.cfg.SwitchCLI {
		if err := clicreds.Recover(store.Root(), a.cfg.ActiveProfile, a.profileIDs()); err != nil {
			logf("finish interrupted CLI login switch: %v", err)
			warnDialog("Claude Code login was not switched: " + err.Error())
		}
	}

	a.usageClient = usage.NewClient()

	if a.cfg.LaunchAtLogin && login.Supported() {
		if err := login.Enable(); err != nil {
			logf("launch at login: %v", err)
		}
	}
	if err := hotkey.Listen(func(n int) {
		if n == 0 {
			a.runOp(a.doCycle)
			return
		}
		a.runOp(func() error { return a.doSwitchAt(n - 1) })
	}); err != nil {
		logf("hotkey: %v", err)
	}

	a.buildAndSetMenu()
	go func() {
		a.firstRunAskLoginIfNeeded()
		a.firstRunIfNeeded()
	}()
	go a.startStatsLoop()
	go a.startUpdateCheckLoop()
	go a.watchParallelWindows()
	go a.watchInbox()

	// Read in the MCP servers and instruction files the tools already have,
	// once; nothing is written until something is changed here.
	a.queueOp(func() error {
		if a.cfg.MCPImported {
			return a.loadInstructionsOnce()
		}
		if err := a.doMCPImport(); err != nil {
			logf("mcp import: %v", err)
		}
		return a.loadInstructionsOnce()
	})
	if exe, err := os.Executable(); err == nil {
		if err := urlevent.Register(exe); err != nil {
			logf("register %s:// links: %v", deeplink.Scheme, err)
		}
	}
	links := urlevent.Listen(store.Root())
	go func() {
		if link := linkArg(); link != "" {
			a.handleLink(link)
		}
		for link := range links {
			a.handleLink(link)
		}
	}()
}

// warnDialog shows a warning without holding up the caller.
var warnDialog = func(msg string) {
	go func() { _ = zenity.Warning(msg, zenity.Title("CD-Switcher")) }()
}

func (a *app) openSwitcher() error {
	sw, err := switcher.New(a.store)
	if err != nil {
		return err
	}
	sw.Recovered = func(dirs []string) {
		where := strings.Join(dirs, "\n")
		logf("undid an interrupted switch; live data moved to %s", where)
		warnDialog("An account switch was interrupted earlier, so Claude's data folder could hold a mix of two accounts. " +
			"CD-Switcher undid that switch.\n\nWhat was in the way, including anything you did in Claude since, was moved to:\n" + where +
			"\n\nDelete it once you are sure nothing in it is missing.")
	}
	a.sw = sw
	if kept, err := sw.KeepOldBackup(); err != nil {
		logf("keep old backup: %v", err)
	} else if kept != "" {
		logf("old backup kept as %s", kept)
		warnDialog("An older version of CD-Switcher left a backup of Claude's data behind. " +
			"Nothing was changed in Claude. The backup is now here:\n" + kept +
			"\n\nIt can hold a login. Delete it if no account is missing anything.")
	}
	return nil
}

// recoverAtStart undoes a switch that a crash cut off. While Claude runs, that
// has to wait for the next operation that quits it.
func (a *app) recoverAtStart(running bool) {
	if !a.cfg.Swapping {
		return
	}
	if running {
		warnDialog("The last account switch was interrupted, so Claude may be showing the wrong account. " +
			"CD-Switcher will undo that switch before it next changes accounts, and move anything in the way to a folder beside Claude's data folder.\n\n" +
			"To undo it now, quit Claude and all its windows, then quit CD-Switcher and open it again.")
		return
	}
	if err := a.sw.Recover(a.cfg); err != nil {
		logf("%v", err)
		warnDialog("The last account switch was interrupted and is not undone yet. CD-Switcher will try again before it next changes accounts.\n\n" + err.Error())
	}
}

// lockInstance refuses to run beside another CD-Switcher. Each keeps its own
// idea of the active account, so two of them would save one account's login
// under another's name.
func (a *app) lockInstance() error {
	l, err := fslock.LockFile(filepath.Join(a.store.Root(), "app.lock"), 0)
	if errors.Is(err, fslock.ErrBusy) {
		return errors.New("CD-Switcher is already running. Look for its icon in the menu bar or system tray.")
	}
	if err != nil {
		logf("instance lock: %v", err) // a filesystem without locks
	}
	a.instance = l
	return nil
}

// linkArg is a cdswitcher:// link passed on the command line, if any.
func linkArg() string {
	for _, arg := range os.Args[1:] {
		if strings.HasPrefix(arg, deeplink.Scheme+"://") {
			return arg
		}
	}
	return ""
}

// buildAndSetMenu rebuilds the tray icon and, when it is open, the menu-bar panel.
// It must run on the UI thread (called directly pre-Run, via fyne.Do after).
func (a *app) buildAndSetMenu() {
	// Snapshot everything the icon needs under the lock: the worker goroutine
	// mutates a.cfg's slice/fields concurrently, so we must not read them after
	// unlocking.
	a.mu.Lock()
	profiles := append([]profile.Profile(nil), a.cfg.Profiles...)
	active, hasActive := a.cfg.Active()
	showMultiple := a.cfg.ShowMultipleProfiles
	a.mu.Unlock()

	a.updateTrayIcon(profiles, active.ID, hasActive, showMultiple)
	a.ensurePanel()
	a.setTrayMenu(profiles, active.ID, hasActive)
	if a.panelShowing() {
		a.panelWin.SetContent(a.panelContent())
	}
}

// refresh rebuilds the menu and the open panel on the UI thread
// from a background goroutine.
func (a *app) refresh() {
	fyne.Do(func() {
		a.buildAndSetMenu()
	})
}

// statsInterval is the background usage-stats poll cadence. The endpoint is
// undocumented, so this is kept infrequent.
const statsInterval = 5 * time.Minute

// statsMinAge skips refetching a profile whose cached stats are still this
// fresh, so repeated refreshes don't spam the endpoint.
const statsMinAge = 60 * time.Second

// restorePollInterval is how often side-by-side windows are checked for having
// vanished.
const restorePollInterval = 5 * time.Second

// watchParallelWindows reopens side-by-side windows that Claude closed to
// install an update. Claude's updater relaunches without --user-data-dir, so
// the windows would otherwise stay gone. Windows the user closed themselves are
// left alone: only an update restart in Claude's log triggers a reopen.
func (a *app) watchParallelWindows() {
	r := switcher.NewRestorer()
	for range time.Tick(restorePollInterval) {
		a.mu.Lock()
		parallel := a.cfg.IsParallel()
		var ids []string
		for _, p := range a.cfg.Profiles {
			ids = append(ids, p.ID)
		}
		a.mu.Unlock()
		if !parallel {
			a.parallelMu.Lock()
			a.parallelRunning = nil
			a.parallelMu.Unlock()
			r = switcher.NewRestorer()
			continue
		}

		running := a.refreshParallelRunning(ids)

		updateQuit, _ := claude.LastUpdateQuit()
		now := time.Now()
		r.Observe(now, ids, running, updateQuit)

		due := r.Due(now)
		if len(due) == 0 {
			continue
		}
		// One operation for all windows: runOp drops a second request while one
		// is queued, and the worker keeps file changes from overlapping.
		select {
		case a.ops <- func() error { return a.doRestoreParallel(due) }:
			r.Done(due)
		default: // worker is busy; try again next tick
		}
	}
}

func (a *app) refreshParallelRunning(ids []string) map[string]bool {
	running := map[string]bool{}
	if dirs, err := claude.RunningDataDirs(); err == nil {
		for _, dir := range dirs {
			for _, id := range ids {
				if abs, err := filepath.Abs(a.store.ProfileDir(id)); err == nil && filepath.Clean(abs) == dir {
					running[id] = true
				}
			}
		}
	}
	a.parallelMu.Lock()
	a.parallelRunning = running
	a.parallelMu.Unlock()
	return running
}

func (a *app) cachedParallelRunning() map[string]bool {
	a.parallelMu.Lock()
	defer a.parallelMu.Unlock()
	out := make(map[string]bool, len(a.parallelRunning))
	for k, v := range a.parallelRunning {
		out[k] = v
	}
	return out
}

// doRestoreParallel reopens windows that an update restart closed.
func (a *app) doRestoreParallel(ids []string) error {
	if a.sw == nil {
		return errors.New("Claude Desktop data directory not found")
	}
	for _, id := range ids {
		p, ok := a.cfg.Find(id)
		if !ok {
			continue
		}
		logf("reopening side-by-side window for %q after a Claude update", p.Label)
		if err := a.sw.OpenParallel(a.cfg, id); err != nil {
			return err
		}
	}
	return nil
}

// startStatsLoop fetches usage stats once immediately, then on a timer, for
// as long as the app runs. It never touches a.ops/opWorker (reserved for
// file-mutating account operations) and never blocks the UI thread.
func (a *app) startStatsLoop() {
	a.refreshStats(statsMinAge)
	a.maybeWeeklySummary()
	for range time.Tick(statsInterval) {
		a.refreshStats(statsMinAge)
		a.maybeWeeklySummary()
	}
}

// summaryEvery is how often the usage summary notification goes out.
const summaryEvery = 7 * 24 * time.Hour

// maybeWeeklySummary sends one notification covering the last seven days of
// each account's peaks. The first call only starts the clock, since there is
// nothing to summarize yet.
func (a *app) maybeWeeklySummary() {
	a.mu.Lock()
	first := a.cfg.LastSummary.IsZero()
	due := first || time.Since(a.cfg.LastSummary) >= summaryEvery
	profiles := append([]profile.Profile(nil), a.cfg.Profiles...)
	if due {
		a.cfg.LastSummary = time.Now()
		if err := a.store.Save(a.cfg); err != nil {
			logf("weekly summary: save config: %v", err)
		}
	}
	a.mu.Unlock()
	if !due || first {
		return
	}

	var parts []string
	for _, p := range profiles {
		d, err := usage.LoadDaily(a.store.DailyPath(p.ID))
		if err != nil {
			continue
		}
		sum, days := d.Summary(time.Now(), 7)
		if days == 0 {
			continue
		}
		part := fmt.Sprintf("%s: peak %.0f%% session, %.0f%% weekly", p.Label, sum.PeakSession, sum.PeakWeek)
		if sum.Hits > 0 {
			part += fmt.Sprintf(", limit hit %d×", sum.Hits)
		}
		parts = append(parts, part)
	}
	if len(parts) > 0 {
		_ = zenity.Notify("Last 7 days · " + strings.Join(parts, " · "))
	}
}

// updateCheckInterval is how often the background loop checks GitHub for a
// new release when Automatic Updates is on.
const updateCheckInterval = 24 * time.Hour

// startUpdateCheckLoop checks for a new release once at startup (if the last
// check is more than a day old) and then once a day for as long as the app
// runs, as long as Automatic Updates stays enabled. It never touches
// a.ops/opWorker, same reasoning as startStatsLoop: a GitHub request must
// never be able to stall an account switch or vice versa.
func (a *app) startUpdateCheckLoop() {
	a.mu.Lock()
	due := a.cfg.AutoCheckUpdatesEnabled() && time.Since(a.cfg.LastUpdateCheck) > updateCheckInterval
	a.mu.Unlock()
	if due {
		a.checkForUpdates()
	}
	for range time.Tick(updateCheckInterval) {
		a.mu.Lock()
		enabled := a.cfg.AutoCheckUpdatesEnabled()
		a.mu.Unlock()
		if enabled {
			a.checkForUpdates()
		}
	}
}

// checkForUpdates fetches the latest GitHub release and caches it in a.cfg,
// then repaints the tray menu. A second call while one is already in
// flight (a user click racing the daily timer) is dropped rather than
// racing two writes to a.cfg.
func (a *app) checkForUpdates() {
	a.mu.Lock()
	if a.updateChecking {
		a.mu.Unlock()
		return
	}
	a.updateChecking = true
	a.mu.Unlock()
	a.refresh()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	rel, err := updatecheck.Latest(ctx)
	cancel()
	if err != nil {
		logf("update check failed: %v", err)
	}

	a.mu.Lock()
	a.updateChecking = false
	a.cfg.LastUpdateCheck = time.Now()
	if err == nil {
		a.cfg.LatestVersion = rel.Version
		a.cfg.LatestVersionURL = rel.URL
	}
	saveErr := a.store.Save(a.cfg)
	a.mu.Unlock()
	if saveErr != nil {
		logf("update check: save config: %v", saveErr)
	}
	a.refresh()
}

// installUpdate replaces the running app with the release when it can, and
// otherwise (a dev build, a read-only install location, another OS, or any
// failure) opens the release page so the update is never a dead end.
func (a *app) installUpdate(tag, pageURL string) {
	if selfupdate.Supported() && a.updating.CompareAndSwap(false, true) {
		defer a.updating.Store(false)
		_ = zenity.Notify("Downloading " + tag + "…")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		err := selfupdate.Install(ctx, selfupdate.DMGURL(tag))
		if err == nil {
			fyne.Do(a.fyneApp.Quit) // the helper swaps the app in once we exit
			return
		}
		logf("install update: %v", err)
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		logf("update menu: bad release URL %q: %v", pageURL, err)
		return
	}
	if err := a.fyneApp.OpenURL(u); err != nil {
		logf("update menu: open release URL: %v", err)
	}
}

// updateMenuItem is the tray menu's update row — this is the only UI for
// checking updates; there is deliberately no Settings tab for it, so it works
// without opening that window. Three states: a disabled "Checking…" row while
// a check is running, "Update available: vX" opening the release page once
// one is found, or a plain "Check for Updates" action otherwise.
func (a *app) updateMenuItem() *fyne.MenuItem {
	a.mu.Lock()
	checking := a.updateChecking
	latest := a.cfg.LatestVersion
	latestURL := a.cfg.LatestVersionURL
	a.mu.Unlock()

	switch {
	case checking:
		it := fyne.NewMenuItem("Checking for updates…", nil)
		it.Disabled = true
		return it
	case latest != "" && updatecheck.IsNewer(version, latest):
		label := fmt.Sprintf("Update available: %s", latest)
		if selfupdate.Supported() {
			label = fmt.Sprintf("Install update: %s", latest)
		}
		return fyne.NewMenuItem(label, func() { go a.installUpdate(latest, latestURL) })
	default:
		return fyne.NewMenuItem("Check for Updates", func() { go a.checkForUpdates() })
	}
}

// refreshStats fetches usage stats for every profile not refreshed within
// minAge, concurrently, then repaints the menu and panel once.
func (a *app) refreshStats(minAge time.Duration) {
	if !a.statsRefreshing.CompareAndSwap(false, true) {
		return
	}
	defer a.statsRefreshing.Store(false)

	a.mu.Lock()
	profiles := append([]profile.Profile(nil), a.cfg.Profiles...)
	a.mu.Unlock()

	var pending []string
	for _, p := range profiles {
		a.statsMu.Lock()
		entry, ok := a.statsCache[p.ID]
		a.statsMu.Unlock()
		if ok && time.Since(entry.fetchedAt) < minAge {
			continue
		}
		pending = append(pending, p.ID)
	}

	// Spins the tray icon for as long as any profile or quota is still syncing.
	start := time.Now()
	a.beginAnim()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.refreshOtherQuotas(minAge)
	}()
	for _, id := range pending {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			a.refreshOneStat(id)
		}(id)
	}
	wg.Wait()

	sleepRemaining(start)
	a.endAnim()
	a.refresh()
}

// refreshOneStat decrypts one profile's cached credential and fetches its
// usage stats. Both steps are best-effort: any failure is stored as "stats
// unavailable" rather than surfaced as an app error, since inactive profiles'
// tokens may simply have expired.
func (a *app) refreshOneStat(id string) {
	dir, inUse := a.credentialDir(id)
	cred, err := secret.SessionCredential(dir)
	if err != nil {
		logf("stats: decrypt failed for %q: %v", id, err)
		a.setStatEntry(id, statEntry{err: err})
		return
	}
	// Claude Code reports this account's limits on every response once its
	// statusline hook is installed. A recent reading saves the API call, and
	// an older one still beats an API failure.
	account, org := usage.AccountFromCacheKey(cred.CacheKey)
	snap, haveSnap := ratelimits.Read(a.store.Root(), account, org)
	if haveSnap && account != "" && snap.Email != "" {
		a.statsMu.Lock()
		e := a.statsCache[id]
		e.email = snap.Email
		if a.statsCache == nil {
			a.statsCache = map[string]statEntry{}
		}
		a.statsCache[id] = e
		a.statsMu.Unlock()
	}
	if haveSnap && account != "" && time.Since(snap.At) < statsInterval {
		a.useClaudeCodeReading(id, cred.SubscriptionType, cred.RateLimitTier, snap)
		return
	}

	expiring := !cred.ExpiresAt.IsZero() && time.Until(cred.ExpiresAt) < 2*time.Minute
	if expiring && cred.RefreshToken != "" && !inUse && secret.CanStoreRefreshed() && a.claimRefresh(id) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		refreshed, rerr := a.usageClient.Refresh(ctx, cred.RefreshToken, usage.ScopeFromCacheKey(cred.CacheKey))
		cancel()
		if rerr != nil {
			logf("stats: refresh failed for %q: %v", id, rerr)
		} else {
			cred.Token = refreshed.Access
			cred.ExpiresAt = refreshed.ExpiresAt
			if refreshed.Refresh != "" {
				cred.RefreshToken = refreshed.Refresh
				if werr := secret.UpdateStoredToken(dir, cred); werr != nil {
					logf("stats: could not store refreshed token for %q: %v", id, werr)
				}
			}
		}
		a.refreshes.Done()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stats, err := a.usageClient.Fetch(ctx, cred.Token)
	if err != nil {
		logf("stats: fetch failed for %q: %v", id, err)
		a.statsMu.Lock()
		prev := a.statsCache[id]
		a.statsMu.Unlock()
		if haveSnap && account != "" && snap.At.After(prev.fetchedAt) {
			a.useClaudeCodeReading(id, cred.SubscriptionType, cred.RateLimitTier, snap)
			return
		}
		a.setStatEntry(id, statEntry{err: err})
		return
	}
	now := time.Now()
	a.setStatEntry(id, statEntry{
		stats: stats, fetchedAt: now,
		plan: cred.SubscriptionType, tier: cred.RateLimitTier,
	})
	a.recordStats(id, stats, now)
}

// useClaudeCodeReading stores a statusline reading as the account's stats,
// keeping the model meters and spend from the last API fetch.
func (a *app) useClaudeCodeReading(id, plan, tier string, snap ratelimits.Snapshot) {
	a.statsMu.Lock()
	prev := a.statsCache[id]
	a.statsMu.Unlock()
	stats := prev.stats.WithWindows(snap.FiveHour.Percent, snap.FiveHour.ResetsAt, snap.FiveHour.Present,
		snap.SevenDay.Percent, snap.SevenDay.ResetsAt, snap.SevenDay.Present)
	a.setStatEntry(id, statEntry{stats: stats, fetchedAt: snap.At, plan: plan, tier: tier, fromClaudeCode: true, email: snap.Email})
	a.recordStats(id, stats, snap.At)
}

// recordStats keeps the history and daily peaks and runs the alerts and
// auto-switch for a fresh reading.
func (a *app) recordStats(id string, stats usage.Stats, now time.Time) {
	sample := usage.Sample{Time: now, FiveHour: stats.FiveHour.Utilization, SevenDay: stats.SevenDay.Utilization}
	hPath := a.historyPath(id)
	if err := usage.AppendHistory(hPath, sample); err != nil {
		logf("stats: append history failed for %q: %v", id, err)
	}
	dPath := a.store.DailyPath(id)
	if err := os.MkdirAll(filepath.Dir(dPath), 0o700); err == nil {
		err = usage.RecordDaily(dPath, now, stats.FiveHour.Utilization, stats.SevenDay.Utilization, stats.FiveHour.ResetsAt.Unix())
		if err != nil {
			logf("stats: record daily failed for %q: %v", id, err)
		}
	}
	hist, _ := usage.LoadHistory(hPath)
	daily, _ := usage.LoadDaily(dPath)
	a.statsMu.Lock()
	if e, ok := a.statsCache[id]; ok {
		e.history, e.historyLoaded = hist, true
		e.daily, e.dailyLoaded = daily, true
		a.statsCache[id] = e
	}
	a.statsMu.Unlock()
	a.maybeWarn(id, stats)
	a.maybeAutoSwitch(id, stats)
}

// credentialDir is where a profile's freshest token lives: the live data
// directory for the active account in switch mode, otherwise its snapshot.
// inUse reports that a Claude window owns that directory. Claude refreshes
// the token itself then, and a refresh from here would consume a refresh
// token Claude still holds and could log that window out.
func (a *app) credentialDir(id string) (dir string, inUse bool) {
	a.mu.Lock()
	active := id == a.cfg.ActiveProfile
	parallel := a.cfg.IsParallel()
	sw := a.sw
	a.mu.Unlock()
	dir = a.store.ProfileDir(id)
	if parallel {
		running, _ := claude.DataDirRunning(dir)
		return dir, running
	}
	if active && sw != nil {
		return sw.LiveDir(), true
	}
	return dir, false
}

// claimRefresh reports whether id's saved token may be refreshed now, and if
// so holds back operations until a.refreshes.Done. A switch in between would
// copy out the old refresh token, which the server has just retired.
func (a *app) claimRefresh(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg.IsParallel() {
		if running, err := claude.DataDirRunning(a.store.ProfileDir(id)); err != nil || running {
			return false
		}
	} else if id == a.cfg.ActiveProfile {
		return false
	}
	a.refreshes.Add(1)
	return true
}

// maybeAutoSwitch switches away from the active profile once its session
// usage reaches the auto-switch percent, picking whichever other profile has the most room left.
// It only applies to the active profile in switch mode (side-by-side already
// keeps every account open) and fires once per reset window, the same
// debounce scheme maybeWarn uses for limit notifications.
func (a *app) maybeAutoSwitch(id string, stats usage.Stats) {
	a.mu.Lock()
	enabled := a.cfg.AutoSwitchOnLimit
	isActive := id == a.cfg.ActiveProfile
	parallel := a.cfg.IsParallel()
	threshold := a.cfg.AutoSwitchPercent()
	profiles := append([]profile.Profile(nil), a.cfg.Profiles...)
	a.mu.Unlock()
	if !enabled || !isActive || parallel {
		return
	}

	if stats.FiveHour.Utilization < float64(threshold) {
		a.forgetAlerts(id, "autoswitch")
		return
	}
	// Only move to an account that is itself under the threshold, or two
	// busy accounts would keep switching back and forth.
	target, ok := a.autoSwitchTarget(profiles, id, float64(threshold))
	if !ok {
		return
	}

	key := alertKey{id: id, window: "autoswitch", resetUnix: stats.FiveHour.ResetsAt.Unix()}
	a.alertMu.Lock()
	if a.alerted == nil {
		a.alerted = map[alertKey]struct{}{}
	}
	if _, seen := a.alerted[key]; seen {
		a.alertMu.Unlock()
		return
	}
	a.alerted[key] = struct{}{}
	a.alertMu.Unlock()

	logf("auto-switch: %q hit %d%% session usage, switching to %q", id, threshold, target)
	a.runOp(func() error { return a.doSwitch(target) })
}

// autoSwitchTarget picks the account auto-switch moves to, by the chosen
// strategy, among accounts other than from that are not excluded and are
// under the threshold.
func (a *app) autoSwitchTarget(profiles []profile.Profile, from string, threshold float64) (string, bool) {
	a.mu.Lock()
	strategy := a.cfg.AutoSwitchStrategy
	a.mu.Unlock()
	loads := a.loads(profiles)
	for i, p := range profiles {
		if p.ID == from || p.NoAutoSwitch {
			loads[i].Ready = false
		}
	}
	var best usage.AccountLoad
	var ok bool
	if strategy == profile.StrategyConsumeFirst {
		best, ok = usage.ConsumeFirst(loads, threshold)
	} else {
		best, ok = usage.Freest(loads)
	}
	if !ok || best.Session >= threshold {
		return "", false
	}
	return best.ID, true
}

// historyPath is where a profile's usage-percentage history is persisted,
// so the Settings-window chart survives app restarts.
func (a *app) historyPath(id string) string {
	p := a.store.HistoryPath(id)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	old := filepath.Join(a.store.ProfileDir(id), "usage_history.json")
	if b, err := os.ReadFile(old); err == nil {
		if mk := os.MkdirAll(filepath.Dir(p), 0o700); mk == nil {
			_ = os.WriteFile(p, b, 0o600)
			return p
		}
		return old
	}
	return p
}

func (a *app) setStatEntry(id string, next statEntry) {
	a.statsMu.Lock()
	prev, hadPrev := a.statsCache[id]
	a.statsMu.Unlock()

	if !hadPrev || !prev.historyLoaded {
		prev.history, _ = usage.LoadHistory(a.historyPath(id))
		prev.historyLoaded = true
	}
	if !hadPrev || !prev.dailyLoaded {
		prev.daily, _ = usage.LoadDaily(a.store.DailyPath(id))
		prev.dailyLoaded = true
	}

	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	if next.err != nil {
		if hadPrev && !prev.fetchedAt.IsZero() {
			next.stats, next.fetchedAt = prev.stats, prev.fetchedAt
			next.plan, next.tier = prev.plan, prev.tier
		}
	}
	if next.email == "" {
		next.email = prev.email
	}
	next.history, next.historyLoaded = prev.history, prev.historyLoaded
	next.daily, next.dailyLoaded = prev.daily, prev.dailyLoaded
	next.stats = next.stats.Rolled(time.Now())
	if a.statsCache == nil {
		a.statsCache = map[string]statEntry{}
	}
	a.statsCache[id] = next
}

func (a *app) cachedHistory(id string) []usage.Sample {
	if id == "" {
		return nil
	}
	a.statsMu.Lock()
	e, ok := a.statsCache[id]
	a.statsMu.Unlock()
	if ok && e.historyLoaded {
		return e.history
	}
	h, err := usage.LoadHistory(a.historyPath(id))
	if err != nil {
		return nil
	}
	a.statsMu.Lock()
	if a.statsCache == nil {
		a.statsCache = map[string]statEntry{}
	}
	e = a.statsCache[id]
	e.history, e.historyLoaded = h, true
	a.statsCache[id] = e
	a.statsMu.Unlock()
	return h
}

func (a *app) cachedDaily(id string) usage.Daily {
	if id == "" {
		return usage.Daily{}
	}
	a.statsMu.Lock()
	e, ok := a.statsCache[id]
	a.statsMu.Unlock()
	if ok && e.dailyLoaded {
		return e.daily
	}
	d, err := usage.LoadDaily(a.store.DailyPath(id))
	if err != nil {
		return usage.Daily{}
	}
	a.statsMu.Lock()
	if a.statsCache == nil {
		a.statsCache = map[string]statEntry{}
	}
	e = a.statsCache[id]
	e.daily, e.dailyLoaded = d, true
	a.statsCache[id] = e
	a.statsMu.Unlock()
	return d
}

// statLinesFor renders a profile's cached usage stats for the tray dropdown.
// The session and weekly rows carry a coloured ring gauge and stay enabled
// (clicking opens Settings) so macOS doesn't grey the colour out; the plan,
// token and spend rows are dimmed secondary text. A single "—" row until the
// first successful fetch.
func (a *app) statLinesFor(id string) []*fyne.MenuItem {
	a.statsMu.Lock()
	e, ok := a.statsCache[id]
	a.statsMu.Unlock()
	if !ok || e.fetchedAt.IsZero() {
		return []*fyne.MenuItem{dimItem("usage: —")}
	}
	// One dimmed line under the account name: plan, org, and whether the
	// numbers below are from the last successful fetch.
	head := e.plan
	if e.tier != "" {
		head += " · " + e.tier
	}
	if e.email != "" && !strings.EqualFold(e.email, labelOf(a, id)) {
		head = strings.TrimSuffix(e.email+" · "+head, " · ")
	}
	if e.err != nil {
		if head != "" {
			head += " · "
		}
		head += "stale"
	}
	var items []*fyne.MenuItem
	if head != "" {
		items = append(items, dimItem(head))
	}
	fh, sd := e.stats.FiveHour, e.stats.SevenDay
	session := fmt.Sprintf("Session %.0f%% · resets %s", fh.Utilization, fh.ResetsAt.Local().Format("3:04pm"))
	if history := a.cachedHistory(id); len(history) > 0 {
		if eta, ok := usage.ForecastSession(history, time.Now(), fh.ResetsAt); ok {
			session += " · full ~" + eta.Local().Format("3:04pm")
		}
	}
	items = append(items,
		a.gaugeItem(session, fh.Utilization, a.onTrayTap),
		a.gaugeItem(fmt.Sprintf("Weekly %.0f%% · resets %s",
			sd.Utilization, sd.ResetsAt.Local().Format("Mon Jan 2")), sd.Utilization, a.onTrayTap),
	)
	// Accounts with Fable get its own weekly limit; the other model meters
	// stay in Settings.
	for _, m := range e.stats.Meters() {
		if strings.Contains(strings.ToLower(m.Label), "fable") {
			items = append(items, a.gaugeItem(fmt.Sprintf("%s %.0f%% · resets %s",
				m.Label, m.Utilization, m.ResetsAt.Local().Format("Mon Jan 2")), m.Utilization, a.onTrayTap))
		}
	}
	if short := e.stats.Tokens.Short(); short != "" {
		items = append(items, dimItem("tokens "+short))
	}
	if spend := e.stats.ExtraUsage.SpendLabel(); spend != "" {
		items = append(items, dimItem(spend))
	}
	return items
}

// labelOf is the label the user gave a profile.
func labelOf(a *app, id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, _ := a.cfg.Find(id)
	return p.Label
}

func dimItem(label string) *fyne.MenuItem {
	it := fyne.NewMenuItem(label, nil)
	it.Disabled = true
	return it
}

func (a *app) gaugeItem(label string, pct float64, action func()) *fyne.MenuItem {
	it := fyne.NewMenuItem(label, action)
	key := int(math.Round(pct))
	if a.gaugeIcons == nil {
		a.gaugeIcons = map[int]fyne.Resource{}
	}
	res, ok := a.gaugeIcons[key]
	if !ok {
		res = fyne.NewStaticResource(fmt.Sprintf("gauge%d.png", key), icon.Gauge(float64(key)))
		a.gaugeIcons[key] = res
	}
	it.Icon = res
	return it
}

// runOp hands an account operation to the worker and returns immediately so the
// UI thread is never blocked by a switch (quit/launch can take seconds). If an
// operation is already queued, the extra click is coalesced away.
func (a *app) runOp(fn func() error) {
	select {
	case a.ops <- fn:
	default:
		logf("ignoring click: an operation is already in progress")
		_ = zenity.Notify("Busy — finishing the previous action…")
	}
}

// opWorker runs queued operations one at a time, off the UI thread.
func (a *app) opWorker() {
	for fn := range a.ops {
		a.execOp(fn)
	}
}

// minSpinDuration is the shortest time the tray icon spins for, even when the
// underlying work (a local file copy, a quickly-rejected network call)
// finishes faster than that. Without this floor, fast operations clear the
// spinner before a single frame is visible.
const minSpinDuration = 700 * time.Millisecond

// execOp runs one operation: shows the spinner, runs the work under the lock
// (panic-contained), then clears the spinner and refreshes the menu.
func (a *app) execOp(fn func() error) {
	a.setBusy(true)
	start := time.Now()
	a.beginAnim()

	err := a.safeRun(fn)

	sleepRemaining(start)
	a.endAnim()
	a.setBusy(false) // also refreshes the menu (new active profile, etc.)

	if err != nil && !errors.Is(err, zenity.ErrCanceled) {
		logf("operation failed: %v", err)
		notifyErr("Operation failed", err)
	}
}

// sleepRemaining blocks until minSpinDuration has passed since start.
func sleepRemaining(start time.Time) {
	if d := minSpinDuration - time.Since(start); d > 0 {
		time.Sleep(d)
	}
}

// safeRun runs fn under the state lock, converting a panic into an error so one
// bad operation can't wedge the lock or take down the tray.
func (a *app) safeRun(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			logf("operation panicked: %v", r)
			err = fmt.Errorf("internal error: %v", r)
		}
	}()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refreshes.Wait()
	return fn()
}

// unlocked runs a dialog from inside an operation without the state lock, so
// the tray menu, spinner and stats keep working while the question is open.
// Operations are serialized by opWorker, so cfg cannot change meanwhile. A
// token refresh can start, and the operation goes on only once it has ended.
func (a *app) unlocked(dialog func() error) error {
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.refreshes.Wait()
	}()
	return dialog()
}

func (a *app) setBusy(b bool) {
	a.mu.Lock()
	a.busy = b
	a.mu.Unlock()
	a.refresh()
}

// beginAnim marks one more reason the tray icon should be spinning —
// switching accounts, adding/saving one, or a stats sync all call this. The
// ticker starts on the first caller and keeps running until the matching
// endAnim calls bring the count back to zero.
func (a *app) beginAnim() {
	a.animMu.Lock()
	defer a.animMu.Unlock()
	a.animCount++
	if a.animCount == 1 {
		a.animStop = make(chan struct{})
		go a.runIconAnim(a.animStop)
	}
}

// endAnim releases one beginAnim call, stopping the ticker once nothing else
// still needs it.
func (a *app) endAnim() {
	a.animMu.Lock()
	defer a.animMu.Unlock()
	a.animCount--
	if a.animCount <= 0 {
		a.animCount = 0
		close(a.animStop)
		a.animStop = nil
	}
}

// runIconAnim cycles the tray icon through the spinner frames until stop is
// closed, giving at-a-glance "working" feedback in the menu bar (Fyne trays
// show an icon, not a text title).
func (a *app) runIconAnim(stop chan struct{}) {
	t := time.NewTicker(110 * time.Millisecond)
	defer t.Stop()
	for i := 0; ; i++ {
		select {
		case <-stop:
			fyne.Do(func() { a.desk.SetSystemTrayIcon(a.restIcon) })
			return
		case <-t.C:
			frame := a.spin[i%len(a.spin)]
			fyne.Do(func() { a.desk.SetSystemTrayIcon(frame) })
		}
	}
}

// updateTrayIcon sets the tray icon for the current profile list: the plain
// app icon normally, or (when Show Multiple Profiles is on and there is more
// than one profile) a composite strip with one swatch per profile and a ring
// around the active one. Skipped while the spin animation owns the icon; its
// own stop handler picks up a.restIcon once it finishes.
func (a *app) updateTrayIcon(profiles []profile.Profile, activeID string, hasActive, showMultiple bool) {
	next := a.normalIcon
	key := "normal"
	if showMultiple && len(profiles) > 1 {
		activeIndex := -1
		if hasActive {
			for i, p := range profiles {
				if p.ID == activeID {
					activeIndex = i
					break
				}
			}
		}
		colors := make([]int, len(profiles))
		for i, p := range profiles {
			colors[i] = p.ColorIndex(i)
		}
		key = fmt.Sprintf("cd-switcher-multi-%d-%d-%v", len(profiles), activeIndex, colors)
		if key == a.restIconKey && a.restIcon != nil {
			next = a.restIcon
		} else {
			data := icon.MultiProfileIconColors(colors, activeIndex)
			next = fyne.NewStaticResource(key, data)
		}
	} else if hasActive {
		if pct, ok := a.sessionPercent(activeID); ok {
			key = fmt.Sprintf("cd-switcher-gauge-%.0f", pct)
			if key == a.restIconKey && a.restIcon != nil {
				next = a.restIcon
			} else {
				next = fyne.NewStaticResource(key, icon.TrayGauge(pct))
			}
		}
	}
	a.restIcon = next
	a.restIconKey = key

	a.animMu.Lock()
	spinning := a.animCount > 0
	a.animMu.Unlock()
	if !spinning {
		a.desk.SetSystemTrayIcon(next)
	}
}

// sessionPercent is a profile's last-read session utilization, rounded so the
// tray icon only changes when the whole number does.
func (a *app) sessionPercent(id string) (float64, bool) {
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	e, ok := a.statsCache[id]
	if !ok || e.fetchedAt.IsZero() {
		return 0, false
	}
	return math.Round(e.stats.FiveHour.Utilization), true
}

// --- operations (run with a.mu held, on the worker goroutine) ---

func (a *app) doSwitch(id string) error {
	if a.sw == nil {
		return errors.New("Claude Desktop data directory not found")
	}
	if a.cfg.IsParallel() {
		return a.doOpenParallel(id)
	}
	p, _ := a.cfg.Find(id)
	logf("switching to %q (id=%s)", p.Label, id)
	from := a.cfg.ActiveProfile
	switchCLI := a.cfg.SwitchCLI
	if switchCLI {
		// Restore saves again, but only here can the user be asked: before
		// Claude is closed and Claude Code's locks are held.
		if err := a.saveCLI(from); errors.Is(err, clicreds.ErrUnknownOwner) {
			switchCLI = false
			_ = zenity.Notify("Claude Code login was not switched: " + err.Error())
		}
	}
	err := a.sw.SwitchTo(a.cfg, id, func() {
		a.pendingLogin, a.loginFrom = false, ""
		if switchCLI {
			if _, err := clicreds.Restore(a.store.Root(), from, id, a.profileIDs()); err != nil {
				logf("restore CLI login for %q: %v", p.Label, err)
				_ = zenity.Notify("Claude Code login was not switched: " + err.Error())
			}
		}
	})
	if err != nil {
		return err // before the switch is saved, a pending new login stays pending
	}
	logf("switched to %q", p.Label)
	_ = zenity.Notify(fmt.Sprintf("Switched to %s", p.Label))
	return nil
}

// saveCLI saves the live Claude Code login under its owner, before the active
// account changes, and asks when that is not certain.
func (a *app) saveCLI(active string) error {
	err := clicreds.Save(a.store.Root(), active, a.profileIDs(), a.askCLI)
	if err != nil {
		logf("save CLI login: %v", err)
	}
	return err
}

func (a *app) askCLI(q clicreds.Question) bool {
	p, _ := a.cfg.Find(q.ID)
	// An automatic switch must not wait for someone who is away.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return a.unlocked(func() error {
		return zenity.Question(cliQuestion(q, p.Label), zenity.Title("Claude Code login"),
			zenity.OKLabel("Save"), zenity.CancelLabel("Don't save"), zenity.DefaultCancel(), zenity.Context(ctx))
	}) == nil
}

func cliQuestion(q clicreds.Question, label string) string {
	msg := "Claude Code is signed in, but CD-Switcher cannot tell to which account."
	if q.Email != "" {
		msg = fmt.Sprintf("Claude Code is signed in as %s.", q.Email)
	}
	msg += fmt.Sprintf(" Save this login for “%s”?", label)
	if q.OldEmail != "" {
		msg += fmt.Sprintf("\n\nIt replaces the login saved for that account now, %s.", q.OldEmail)
	} else if q.Replaces {
		msg += "\n\nIt replaces the login saved for that account now."
	}
	return msg + "\n\nIf you don't save it, Claude Code stays signed in as it is and no saved login changes."
}

func (a *app) profileIDs() []string {
	ids := make([]string, len(a.cfg.Profiles))
	for i, p := range a.cfg.Profiles {
		ids[i] = p.ID
	}
	return ids
}

func (a *app) doSetMode(mode string) error {
	if a.sw == nil {
		return errors.New("Claude Desktop data directory not found")
	}
	if mode == profile.ModeParallel {
		err := a.unlocked(func() error {
			return zenity.Question(
				"Side by side quits the current Claude window and lets you open each account in its own window.\n\nClaude has to accept a separate data directory for this. If a second window does not stay open, switch back.",
				zenity.Title("Side by side"),
				zenity.OKLabel("Use side by side"),
			)
		})
		if err != nil {
			return err
		}
	}
	if err := a.sw.SetMode(a.cfg, mode); err != nil {
		return err
	}
	if mode == profile.ModeParallel {
		_ = zenity.Notify("Side by side is on. Open each account from the menu.")
	}
	return nil
}

func (a *app) doOpenParallel(id string) error {
	if a.sw == nil {
		return errors.New("Claude Desktop data directory not found")
	}
	p, _ := a.cfg.Find(id)
	logf("opening side-by-side window for %q", p.Label)
	dir, _ := filepath.Abs(a.store.ProfileDir(id))
	already, _ := claude.DataDirRunning(dir)
	if err := a.sw.OpenParallel(a.cfg, id); err != nil {
		return err
	}
	a.parallelMu.Lock()
	if a.parallelRunning == nil {
		a.parallelRunning = map[string]bool{}
	}
	a.parallelRunning[id] = true
	a.parallelMu.Unlock()
	if !already {
		_ = zenity.Notify(fmt.Sprintf("Opened %s", p.Label))
	}
	return nil
}

func (a *app) doCloseParallel(id string) error {
	if a.sw == nil {
		return errors.New("Claude Desktop data directory not found")
	}
	err := a.sw.CloseParallel(id)
	a.parallelMu.Lock()
	delete(a.parallelRunning, id)
	a.parallelMu.Unlock()
	return err
}

func (a *app) doMove(id string, delta int) error {
	if !a.cfg.Move(id, delta) {
		return nil
	}
	return a.store.Save(a.cfg)
}

// freest is the profile with the lowest session utilization among accounts
// that have a successful usage reading.
func (a *app) freest(profiles []profile.Profile) (string, usage.AccountLoad, bool) {
	best, ok := usage.Freest(a.loads(profiles))
	if !ok {
		return "", usage.AccountLoad{}, false
	}
	return best.ID, best, true
}

// loads is each profile's latest session and weekly usage.
func (a *app) loads(profiles []profile.Profile) []usage.AccountLoad {
	loads := make([]usage.AccountLoad, len(profiles))
	a.statsMu.Lock()
	defer a.statsMu.Unlock()
	for i, p := range profiles {
		e, ok := a.statsCache[p.ID]
		loads[i] = usage.AccountLoad{
			ID:           p.ID,
			Session:      e.stats.FiveHour.Utilization,
			Week:         e.stats.SevenDay.Utilization,
			ResetsIn:     time.Until(e.stats.FiveHour.ResetsAt),
			WeekResetsIn: time.Until(e.stats.SevenDay.ResetsAt),
			Ready:        ok && !e.fetchedAt.IsZero(),
		}
	}
	return loads
}

func (a *app) freestMenuItem(profiles []profile.Profile, activeID string, hasActive, parallel bool) (*fyne.MenuItem, bool) {
	if len(profiles) < 2 {
		return nil, false
	}
	id, load, ok := a.freest(profiles)
	if !ok {
		return nil, false
	}
	label := id
	for _, p := range profiles {
		if p.ID == id {
			label = p.Label
			break
		}
	}
	verb := "Switch to"
	if parallel {
		verb = "Open"
	}
	item := fyne.NewMenuItem(fmt.Sprintf("%s %s · %.0f%% session", verb, label, load.Session), func() {
		a.runOp(a.doUseFreest)
	})
	if !parallel && hasActive && id == activeID {
		item.Label = fmt.Sprintf("Most room: %s · %.0f%% session", label, load.Session)
		item.Disabled = true
	}
	return item, true
}

func (a *app) maybeWarn(id string, stats usage.Stats) {
	a.mu.Lock()
	p, found := a.cfg.Find(id)
	threshold := a.cfg.WarnPercent()
	a.mu.Unlock()
	if !found || threshold <= 0 {
		return
	}
	a.warnWindow(p.Label, id, "session", stats.FiveHour, threshold)
	a.warnWindow(p.Label, id, "weekly", stats.SevenDay, threshold)
}

func (a *app) warnWindow(label, id, window string, w usage.Window, threshold int) {
	if w.Utilization < float64(threshold) {
		if a.forgetAlerts(id, window) {
			_ = zenity.Notify(fmt.Sprintf("%s's %s limit has reset.", label, window))
		}
		return
	}
	key := alertKey{id: id, window: window, resetUnix: w.ResetsAt.Unix()}
	a.alertMu.Lock()
	if a.alerted == nil {
		a.alerted = map[alertKey]struct{}{}
	}
	if _, seen := a.alerted[key]; seen {
		a.alertMu.Unlock()
		return
	}
	a.alerted[key] = struct{}{}
	a.alertMu.Unlock()

	msg := fmt.Sprintf("%s is at %.0f%% of its %s limit.", label, w.Utilization, window)
	if !w.ResetsAt.IsZero() {
		msg += " Resets " + w.ResetsAt.Local().Format("Mon 3:04pm") + "."
	}
	_ = zenity.Notify(msg)
}

// forgetAlerts clears a window's alert marks and reports whether one of them
// was for a reset time that has now passed, i.e. the limit really did reset.
func (a *app) forgetAlerts(id, window string) (reset bool) {
	a.alertMu.Lock()
	defer a.alertMu.Unlock()
	for key := range a.alerted {
		if key.id == id && key.window == window {
			if key.resetUnix <= time.Now().Unix() {
				reset = true
			}
			delete(a.alerted, key)
		}
	}
	return reset
}

// doUseFreest switches to, or opens, the account with the lowest session
// utilization. The worker already holds a.mu.
func (a *app) doUseFreest() error {
	id, load, ok := a.freest(a.cfg.Profiles)
	if !ok {
		return errors.New("usage stats are not ready yet")
	}
	if a.cfg.IsParallel() {
		return a.doOpenParallel(id)
	}
	if id == a.cfg.ActiveProfile {
		return nil
	}
	logf("using account with the most room: %s at %.0f%% session", load.ID, load.Session)
	return a.doSwitch(id)
}

func (a *app) doSetWarn(percent int) error {
	a.cfg.WarnAt = &percent
	if err := a.store.Save(a.cfg); err != nil {
		return err
	}
	// Check cached usage against the new threshold now rather than at the next
	// poll. In a goroutine because maybeWarn takes a.mu, which runOp holds.
	go a.recheckWarnings()
	return nil
}

func (a *app) recheckWarnings() {
	a.statsMu.Lock()
	cached := make(map[string]usage.Stats, len(a.statsCache))
	for id, e := range a.statsCache {
		if !e.fetchedAt.IsZero() {
			cached[id] = e.stats
		}
	}
	a.statsMu.Unlock()
	for id, stats := range cached {
		a.maybeWarn(id, stats)
	}
}

func (a *app) doSetAutoSwitchAt(percent int) error {
	a.cfg.AutoSwitchAt = percent
	return a.store.Save(a.cfg)
}

func (a *app) doSetSwitchCLI(on bool) error {
	// Save the current CLI login first, so the next switch back to its account
	// restores that login instead of signing the CLI out.
	if on && !a.cfg.SwitchCLI && a.cfg.ActiveProfile != "" {
		// One that is not saved stays in place, and the next switch asks again.
		if err := a.saveCLI(a.cfg.ActiveProfile); err != nil && !errors.Is(err, clicreds.ErrUnknownOwner) {
			return fmt.Errorf("save the current Claude Code login: %w", err)
		}
	}
	if !on && a.cfg.SwitchCLI {
		if err := clicreds.Save(a.store.Root(), a.cfg.ActiveProfile, a.profileIDs(), nil); err != nil {
			logf("save CLI login: %v", err)
		}
	}
	a.cfg.SwitchCLI = on
	return a.store.Save(a.cfg)
}

// doCycleColor gives an account the next swatch colour in the palette.
func (a *app) doCycleColor(id string) error {
	for i, p := range a.cfg.Profiles {
		if p.ID == id {
			a.cfg.SetColor(id, (p.ColorIndex(i)+1)%icon.PaletteSize())
			return a.store.Save(a.cfg)
		}
	}
	return nil
}

func (a *app) doSetLogin(on bool) error {
	var err error
	if on {
		err = login.Enable()
	} else {
		err = login.Disable()
	}
	if err != nil {
		return err
	}
	a.cfg.LaunchAtLogin = on
	a.cfg.LaunchAtLoginAsked = true
	return a.store.Save(a.cfg)
}

func (a *app) doSetShowMultipleProfiles(on bool) error {
	a.cfg.ShowMultipleProfiles = on
	return a.store.Save(a.cfg)
}

func (a *app) doSetAutoSwitch(on bool) error {
	a.cfg.AutoSwitchOnLimit = on
	return a.store.Save(a.cfg)
}

func (a *app) doSetAutoCheckUpdates(on bool) error {
	a.cfg.AutoCheckUpdates = &on
	return a.store.Save(a.cfg)
}

func (a *app) doCycle() error {
	if len(a.cfg.Profiles) == 0 {
		return nil
	}
	next := 0
	if a.cfg.IsParallel() {
		for i, p := range a.cfg.Profiles {
			dir, _ := filepath.Abs(a.store.ProfileDir(p.ID))
			running, _ := claude.DataDirRunning(dir)
			if running {
				next = (i + 1) % len(a.cfg.Profiles)
			}
		}
		return a.doOpenParallel(a.cfg.Profiles[next].ID)
	}
	for i, p := range a.cfg.Profiles {
		if p.ID == a.cfg.ActiveProfile {
			next = (i + 1) % len(a.cfg.Profiles)
			break
		}
	}
	return a.doSwitch(a.cfg.Profiles[next].ID)
}

// doSwitchAt switches to (or, side by side, opens) the account at position
// i, for the Control-Option-number hotkeys. A position with no account, or
// the account already active, does nothing.
func (a *app) doSwitchAt(i int) error {
	if i < 0 || i >= len(a.cfg.Profiles) {
		return nil
	}
	id := a.cfg.Profiles[i].ID
	if id == a.cfg.ActiveProfile && !a.cfg.IsParallel() {
		return nil
	}
	return a.doSwitch(id)
}

func (a *app) doAddAccount() error {
	if a.sw == nil {
		return errors.New("Claude Desktop data directory not found")
	}
	if a.pendingLogin {
		// A second clear would delete the new login before it is saved.
		return errors.New("save or cancel the account you're adding first")
	}

	err := a.unlocked(func() error {
		return zenity.Question(
			"This will quit Claude Desktop, save your current account, and open a fresh login screen.\n\nSign in to the other account, then choose “Save account” in CD-Switcher.",
			zenity.Title("Add account"),
			zenity.OKLabel("Continue"),
		)
	})
	if err != nil {
		return err // ErrCanceled handled upstream
	}

	if a.cfg.SwitchCLI {
		_ = a.saveCLI(a.cfg.ActiveProfile) // one that is not saved stays in place
	}

	// If we have never captured the current account, do that first so it isn't
	// lost when we clear the live dir for a fresh login.
	if a.cfg.ActiveProfile == "" && len(a.cfg.Profiles) == 0 {
		label, err := a.askLabel("Name the account you're currently signed into:", "Capture current account", "Personal")
		if err != nil {
			return err
		}
		if label == "" {
			label = "Personal"
		}
		p, err := a.newProfile(label)
		if err != nil {
			return err
		}
		if err := a.sw.CaptureAs(a.cfg, p); err != nil {
			return err
		}
	}

	from := a.cfg.ActiveProfile
	err = a.sw.PrepareCleanLogin(a.cfg)
	if a.cfg.ActiveProfile == "" {
		// The live data is cleared even when relaunching Claude failed, so
		// keep Save and Cancel available.
		a.pendingLogin, a.loginFrom = true, from
	}
	return err
}

// doCancelAdd drops the unsaved new login and switches back to the account
// that was active before Add account.
func (a *app) doCancelAdd() error {
	if len(a.cfg.Profiles) == 0 {
		a.pendingLogin = false
		return nil
	}
	id := a.cfg.Profiles[0].ID
	if _, ok := a.cfg.Find(a.loginFrom); ok {
		id = a.loginFrom
	}
	if a.cfg.IsParallel() {
		// doSwitch only opens a window here, so end the pending login first.
		a.cfg.ActiveProfile = id
		if err := a.store.Save(a.cfg); err != nil {
			a.cfg.ActiveProfile = ""
			return err
		}
		a.pendingLogin, a.loginFrom = false, ""
	}
	return a.doSwitch(id) // clears pendingLogin and loginFrom
}

// doRetryClaude looks for Claude Desktop again after it was missing at start,
// and offers the first capture once it is there.
func (a *app) doRetryClaude() error {
	if err := a.openSwitcher(); err != nil {
		return fmt.Errorf("Claude Desktop is still not installed or has not been opened yet: %w", err)
	}
	go a.firstRunIfNeeded()
	return nil
}

// forgetCLI is swapped in tests, which must not reach the real Keychain.
var forgetCLI = clicreds.Forget

// newProfile is a profile for a new account. Its ID can be one that a removed
// account had, whose CLI login must not pass to it if deleting that failed.
func (a *app) newProfile(label string) (profile.Profile, error) {
	p := profile.Profile{ID: a.cfg.NewID(label), Label: label, CreatedAt: time.Now()}
	if err := forgetCLI(a.store.Root(), p.ID); err != nil {
		return p, fmt.Errorf("clear an old Claude Code login saved as %q: %w", p.ID, err)
	}
	return p, nil
}

func (a *app) doSaveAccount() error {
	if a.sw == nil {
		return errors.New("Claude Desktop data directory not found")
	}
	label, err := a.askLabel("Name this account:", "Save account", "Work")
	if err != nil {
		return err
	}
	if label == "" {
		label = "Account"
	}

	p, err := a.newProfile(label)
	if err != nil {
		return err
	}
	if err := a.sw.CaptureAs(a.cfg, p); err != nil {
		return err
	}
	a.pendingLogin = false
	a.loginFrom = ""
	if err := claude.Launch(); err != nil {
		return err
	}
	_ = zenity.Notify(fmt.Sprintf("Saved account: %s", label))
	return nil
}

func (a *app) doRename(id string) error {
	p, ok := a.cfg.Find(id)
	if !ok {
		return fmt.Errorf("profile %q not found", id)
	}
	label, err := a.askLabel("New name for this account:", "Rename account", p.Label)
	if err != nil {
		return err // ErrCanceled handled upstream
	}
	if label == "" || label == p.Label {
		return nil // empty or unchanged: treat as cancel
	}
	a.cfg.Rename(id, label)
	logf("renamed %q -> %q", p.Label, label)
	return a.store.Save(a.cfg)
}

func (a *app) doRemove(id string) error {
	p, ok := a.cfg.Find(id)
	if !ok {
		return fmt.Errorf("profile %q not found", id)
	}
	if len(a.cfg.Profiles) <= 1 {
		return a.unlocked(func() error {
			_ = zenity.Info(
				"This is your only account profile. Rename it, or add another account before removing this one.",
				zenity.Title("Remove account"),
			)
			return nil
		})
	}
	msg := fmt.Sprintf(
		"Remove the account profile “%s”?\n\nThis deletes CD-Switcher's saved snapshot for it. Your live Claude login is not touched.",
		p.Label,
	)
	if a.cfg.ActiveProfile == id {
		msg += "\n\nThis is the active profile, so CD-Switcher will stop tracking it."
	}
	err := a.unlocked(func() error {
		return zenity.Question(msg, zenity.Title("Remove account"), zenity.OKLabel("Remove"))
	})
	if err != nil {
		return err // ErrCanceled handled upstream
	}

	// Update config first so a failed snapshot delete leaves an orphan dir
	// rather than a config that points at a missing snapshot.
	a.cfg.Remove(id)
	if err := a.store.Save(a.cfg); err != nil {
		return err
	}
	if err := clicreds.Forget(a.store.Root(), id); err != nil {
		logf("remove saved CLI login %q: %v", id, err)
	}
	if a.cfg.IsParallel() && a.sw != nil {
		if err := a.sw.CloseParallel(id); err != nil {
			logf("close window for %q before removing it: %v", id, err)
		}
	}
	if err := a.store.RemoveSnapshot(id); err != nil {
		logf("remove snapshot %q failed (config already updated): %v", id, err)
	}
	logf("removed profile %q", p.Label)
	return nil
}

// askLabel shows a text prompt with the state lock released (see unlocked).
func (a *app) askLabel(prompt, title, initial string) (label string, err error) {
	err = a.unlocked(func() error {
		label, err = zenity.Entry(prompt, zenity.Title(title), zenity.EntryText(initial))
		return err
	})
	return label, err
}

// captureCurrent snapshots the currently logged-in account as a new active
// profile, prompting for a label. Quits and relaunches Claude.
func (a *app) captureCurrent(defaultLabel string) error {
	label, err := a.askLabel("Name the account you're currently signed into:", "Capture current account", defaultLabel)
	if err != nil {
		return err
	}
	if label == "" {
		label = defaultLabel
	}
	p, err := a.newProfile(label)
	if err != nil {
		return err
	}
	if err := a.sw.CaptureAs(a.cfg, p); err != nil {
		return err
	}
	if err := claude.Launch(); err != nil {
		return err
	}
	_ = zenity.Notify(fmt.Sprintf("Captured account: %s", label))
	return nil
}

// firstRunAskLoginIfNeeded asks, once, whether to open CD-Switcher
// automatically at login. The Settings checkbox can change the answer later;
// this just keeps the app from nagging about it on every later launch.
func (a *app) firstRunAskLoginIfNeeded() {
	if !login.Supported() {
		return
	}
	a.mu.Lock()
	asked := a.cfg.LaunchAtLoginAsked
	a.mu.Unlock()
	if asked {
		return
	}

	err := zenity.Question(
		"Open CD-Switcher automatically when you log in?\n\nYou can change this later on the General tab.",
		zenity.Title("CD-Switcher setup"),
		zenity.OKLabel("Open at login"),
		zenity.CancelLabel("Not now"),
	)
	if err != nil && !errors.Is(err, zenity.ErrCanceled) {
		notifyErr("Setup failed", err)
		return
	}
	enable := err == nil
	a.runOp(func() error { return a.doSetLogin(enable) })
}

// firstRunIfNeeded offers to capture the current account when no profiles exist.
func (a *app) firstRunIfNeeded() {
	a.mu.Lock()
	empty := len(a.cfg.Profiles) == 0
	ready := a.sw != nil
	a.mu.Unlock()
	if !empty || !ready {
		return
	}

	msg := "Welcome! Capture the account you're currently signed into in Claude Desktop as your first profile?\n\nClaude will briefly quit and reopen."
	if runtime.GOOS == "darwin" {
		msg += "\n\nmacOS will then ask whether cd-switcher may use “Claude Safe Storage”. Choose Always Allow so CD-Switcher can show your usage limits."
	}
	err := zenity.Question(
		msg,
		zenity.Title("CD-Switcher setup"),
		zenity.OKLabel("Capture"),
	)
	if errors.Is(err, zenity.ErrCanceled) {
		return
	}
	if err != nil {
		notifyErr("Setup failed", err)
		return
	}
	a.runOp(func() error { return a.captureCurrent("Personal") })
}

// --- helpers ---

// spinnerResources wraps the icon package's animation frames as Fyne resources.
func spinnerResources() []fyne.Resource {
	frames := icon.SpinnerFrames()
	out := make([]fyne.Resource, len(frames))
	for i, f := range frames {
		out[i] = fyne.NewStaticResource(fmt.Sprintf("cd-switcher-spin-%d", i), f)
	}
	return out
}

// logger writes to <config-dir>/cd-switcher.log so failures that happen while
// the app runs detached from a terminal are diagnosable after the fact.
var logger *log.Logger

// logPath is the log file, shown on the Settings Logs page.
var logPath string

func initLog(root string) {
	logPath = filepath.Join(root, "cd-switcher.log")
	f, err := os.OpenFile(logPath,
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return // logging is best-effort
	}
	logger = log.New(f, "", log.LstdFlags|log.Lmsgprefix)
	logf("--- cd-switcher started ---")
}

func logf(format string, args ...any) {
	if logger != nil {
		logger.Printf(format, args...)
	}
}

func notifyErr(title string, err error) {
	_ = zenity.Error(err.Error(), zenity.Title(title))
}

func fatalDialog(msg string) {
	_ = zenity.Error(msg, zenity.Title("CD-Switcher"))
	os.Exit(1)
}
