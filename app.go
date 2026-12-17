package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/updater"
	"github.com/wailsapp/wails/v3/pkg/updater/providers/github"

	"github.com/jasonsoprovich/seekers-epgp-parser/internal/bankexport"
	"github.com/jasonsoprovich/seekers-epgp-parser/internal/config"
	"github.com/jasonsoprovich/seekers-epgp-parser/internal/eqlogs"
	"github.com/jasonsoprovich/seekers-epgp-parser/internal/items"
	"github.com/jasonsoprovich/seekers-epgp-parser/internal/logmaint"
	"github.com/jasonsoprovich/seekers-epgp-parser/internal/logtail"
	"github.com/jasonsoprovich/seekers-epgp-parser/internal/officerapi"
	"github.com/jasonsoprovich/seekers-epgp-parser/internal/parse"
)

// updateRepo is this app's own GitHub repo — where build-windows.yml
// publishes tagged releases (an exe + a combined SHA256SUMS digest
// sidecar) for the updater below to check against.
const updateRepo = "jasonsoprovich/seekers-epgp-parser"

// App holds the running application's state: an in-memory cache of the
// selected log file, kept in sync with config.json (see ServiceStartup and
// SelectLogFile) so it survives restarts and rebuilds instead of forcing
// a re-pick every time the app relaunches; and a cache of the site's
// leader-tunable EPGP settings (PLAN.md §4i, task 1.6) — this app never
// hardcodes the EP cap, minimum attendance, or decay rates, it fetches
// them.
type App struct {
	app *application.App
	ctx context.Context

	logPath  string
	settings officerapi.Settings

	// tailer follows logPath incrementally (remediation plan Phase 2,
	// task 2.1/2.2) instead of every caller re-reading the whole file with
	// os.ReadFile — a production officer log can approach 1 GB, and this
	// app polls it from two independent watchers every few seconds.
	// Guarded by tailerMu, not liveBidsMu/annMu/activeLogMu — those guard
	// unrelated round/announcement state and swapping the followed file is
	// orthogonal to all of them. Always go through setLogPath to change
	// a.logPath so the tailer never points at a stale file.
	tailerMu      sync.RWMutex
	tailer        *logtail.Tailer
	tailReadLimit int64

	// Guards liveBidsCancel and the round-state fields below — Capture
	// Bids (starts a poller, opens a round), End Round and Submit (stop the
	// poller, close the round) are all Wails-bound methods JS can call
	// back-to-back, so the swap needs to be safe against that, not just the
	// ticking goroutine itself.
	liveBidsMu     sync.Mutex
	liveBidsCancel context.CancelFunc
	// The current round's delivery status (livebidpush.go, remediation
	// plan Phase 2 task 2.4/2.5) — nil when no round is live.
	liveBidsPushStatus *livePushStatus
	// The item a round is currently open for ("" = no round), its window
	// start, whether SubmitBids has finalized it (so the poller's stop path
	// doesn't clear a round the site should now keep as "resolved"), and a
	// log-file swap the active-character watcher wanted to make but deferred
	// because a round was live (applied when the round closes — swapping
	// mid-round would rewind the capture window onto a different file). All
	// under liveBidsMu.
	roundItem string
	// Client-generated, immutable for the life of the round (remediation
	// plan Phase 3 task 3.1) — set once when the round opens (CaptureBids)
	// or is switched to (SwitchBidRound) and carried unchanged through
	// every live-push snapshot and the final SubmitBids call. Lets the site
	// recognize a finalize retry (its own HTTP client already retries once
	// on a transport error or a 502/503/504 — see officerapi.sendWithRetry)
	// as the SAME submission instead of a new one, so a response lost after
	// the write actually succeeded can't double-charge GP or make an
	// automatic retry look like a duplicate drop to the officer.
	roundID    string
	roundStart time.Time
	// Which copy of a duplicate-named item the round is for (itemchoice.go)
	// — resolved when the round opens, overridable via SetBidRoundItem.
	roundItemChoice ItemChoice
	roundResolved   bool
	pendingLogPath  string
	// A lower bound on where the next capture window may start — bumped to
	// "now" whenever a round ends (Discard / Submit / End Round). Without it,
	// re-announcing the SAME item within parse.announcementSessionGap
	// (10 min) makes FindAnnouncementStart merge back into the finished
	// round and re-ingest all its bids (a real bug: hit repeatedly while
	// re-running cmd/simlog against the same log, and it would also happen
	// on a genuine same-item re-drop from the next boss).
	roundFloor time.Time
	// Bidders the officer removed from the LIVE round (RemoveLiveBid),
	// lower-cased name -> cutoff. Every tell from them at or before the
	// cutoff is dropped from the officer's table AND the site snapshot; a
	// fresh tell after it brings them back (same as a re-bid after "cancel
	// my bid"). Reset whenever a new round opens.
	roundRemoved map[string]time.Time

	// The active-character log watcher: when GameDir is set (not a
	// hand-picked file), polls for which eqlog_<char>_<server>.txt is being
	// written to right now and re-points logPath + the announcement watch
	// at it when the officer swaps characters mid-raid. Mirrors the
	// annCancel pattern below.
	activeLogMu     sync.Mutex
	activeLogCancel context.CancelFunc

	// The Bids-tab log watcher: spots the officer's own "<item> send tells"
	// line and emits "bids:announcement" so the frontend can auto-start a
	// round without them typing the item name. annLastSeen advances past
	// each emitted line so the same announcement never fires twice.
	annMu       sync.Mutex
	annCancel   context.CancelFunc
	annLastSeen time.Time

	// A cache of the site's distinct gp_ledger.item_name list, refreshed by
	// the announcement watcher. parse.DetectAnnouncement uses it to tell a
	// real "<item> send tells" from a "send tells" typed mid-sentence — an
	// exact match here accepts a name outright; everything else falls back
	// to the structural looks-like-an-item check. Best-effort: nil (a fetch
	// that never succeeded) just means the structural check stands alone.
	knownItemsMu sync.RWMutex
	knownItems   []string

	// Close-confirmation guard (post-live-test-1 LT-24). The Attendance and
	// Bids panels each report whether they hold work that hasn't been
	// submitted to the site (captured /who snapshots, a live/in-review bid
	// round); main.go's WindowClosing hook checks HasUnsavedWork and asks
	// before quitting. allowQuit is latched true once the officer confirms
	// "discard & quit" so the second close attempt goes straight through.
	attendanceUnsaved atomic.Bool
	bidsUnsaved       atomic.Bool
	allowQuit         atomic.Bool

	// --- Rolls tab: a reference-only /random tracker, confirmed with the
	// leader to need no server or ledger involvement at all — it never
	// calls officerapi and nothing here is ever submitted anywhere. See
	// internal/parse/rolls.go for the detection/bucketing logic; every
	// method below just re-derives the current session list from the log
	// on each call (cheap — the tailer only re-reads newly appended
	// bytes), so there's no background poller/goroutine to manage, unlike
	// Bids' live-push machinery.
	rollsMu           sync.Mutex
	rollWinnerRule    string               // "highest" | "lowest"
	rollClearedBefore time.Time            // "Clear all" floor — events at/before this never show
	rollBoundaries    map[string]time.Time // parse.RangeKey(min,max) -> Stop/Remove forces a fresh session after this time
	rollStopped       map[string]bool      // sessionID -> officer clicked Stop/Determine Winner
	rollRemoved       map[string]bool      // sessionID -> officer clicked Remove
	rollLabels        map[string]string    // sessionID -> officer-typed item name
}

// SetAttendanceUnsaved / SetBidsUnsaved are called by their panels whenever
// their unsent-work state changes. HasUnsavedWork / AllowQuit / SetAllowQuit
// are read/set by main.go's close hook.
func (a *App) SetAttendanceUnsaved(v bool) { a.attendanceUnsaved.Store(v) }
func (a *App) SetBidsUnsaved(v bool)       { a.bidsUnsaved.Store(v) }
func (a *App) HasUnsavedWork() bool        { return a.attendanceUnsaved.Load() || a.bidsUnsaved.Load() }
func (a *App) AllowQuit() bool             { return a.allowQuit.Load() }
func (a *App) SetAllowQuit(v bool)         { a.allowQuit.Store(v) }

func (a *App) snapshotKnownItems() []string {
	a.knownItemsMu.RLock()
	defer a.knownItemsMu.RUnlock()
	return a.knownItems
}

// refreshKnownItems pulls the site's item-name list into the cache.
// Best-effort — a failure leaves the previous snapshot in place.
func (a *App) refreshKnownItems() {
	client, err := a.officerClient()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	items, err := client.FetchItems(ctx)
	if err != nil || len(items) == 0 {
		return
	}
	a.knownItemsMu.Lock()
	a.knownItems = items
	a.knownItemsMu.Unlock()
}

type announcementEvent struct {
	ItemName    string `json:"itemName"`
	AnnouncedAt string `json:"announcedAt"`
}

func NewApp() *App {
	return &App{}
}

// ServiceStartup is Wails v3's replacement for v2's OnStartup(ctx) hook —
// called once the application is running, before any bound method can be
// invoked from the frontend. application.Get() is only valid from this
// point on (main.go's application.New call hasn't returned yet when this
// runs).
func (a *App) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	a.app = application.Get()
	a.ctx = ctx
	a.rollBoundaries = map[string]time.Time{}
	a.rollStopped = map[string]bool{}
	a.rollRemoved = map[string]bool{}
	a.rollLabels = map[string]string{}
	a.rollWinnerRule = "highest"
	if s, err := config.Load(); err == nil {
		_, targetMB := s.LogMaintenanceValues()
		a.tailReadLimit = int64(targetMB) * 1024 * 1024
		a.rollWinnerRule = s.RollWinnerRuleOrDefault()
		a.setLogPath(s.LogPath)
		// If a game folder is configured, re-resolve the active character's
		// log on launch — the officer may have last raided on a different
		// character than the one saved in LogPath.
		if s.GameDir != "" && !s.ManualLogPath {
			if active, ok := a.resolveActiveLog(s.GameDir); ok {
				a.setLogPath(active.Path)
				a.persistLogPath(active.Path)
			}
		}
	}
	// Follow character swaps if a game folder is configured, and watch for
	// "send tells" announcements right away if a log file is already known
	// (both respect their Settings toggles / preconditions).
	a.startActiveLogWatch()
	a.startAnnouncementWatch()
	// Best-effort, same as CheckForUpdate: no API key yet, or no network,
	// just means FetchGuildSettings() below (which every settings-dependent
	// tab should call before trusting a value) does the live fetch instead
	// of returning a warm cache.
	if client, err := a.officerClient(); err == nil {
		if settings, err := client.FetchSettings(a.ctx); err == nil {
			a.settings = settings
		}
	}

	// Wails v3's built-in updater (PLAN.md §11 Phase 13.2), replacing the
	// Phase 7 internal/updatecheck + minio/selfupdate DIY shim. Headless
	// (WindowNone): this app already has its own startup banner (App.tsx)
	// driving CheckForUpdate/InstallUpdate below, so the built-in update
	// window would just be a second, redundant UI. ChecksumAsset points at
	// the combined SHA256SUMS build-windows.yml publishes alongside the
	// exe — same "verify before swapping anything in" guarantee Phase 7.2
	// had, just backed by the framework's verifier instead of a hand-rolled
	// one.
	gh, err := github.New(github.Config{
		Repository:    updateRepo,
		ChecksumAsset: "SHA256SUMS",
	})
	if err != nil {
		return fmt.Errorf("configuring updater: %w", err)
	}
	if err := a.app.Updater.Init(updater.Config{
		CurrentVersion: strings.TrimPrefix(Version, "v"),
		Providers:      []updater.Provider{gh},
		Window:         updater.WindowNone,
	}); err != nil {
		return fmt.Errorf("configuring updater: %w", err)
	}

	return nil
}

// --- Settings ---

func (a *App) SelectLogFile() (string, error) {
	path, err := a.app.Dialog.OpenFile().
		SetTitle("Select your EverQuest log file").
		AddFilter("Log files (*.txt)", "*.txt").
		PromptForSingleSelection()
	if err != nil {
		return "", err
	}
	if path != "" {
		a.setLogPath(path)
		// A hand-picked file wins over game-folder auto-detection: mark it
		// manual so startActiveLogWatch stands down and stops re-pointing
		// logPath on the officer.
		if s, err := config.Load(); err == nil {
			s.LogPath = path
			s.ManualLogPath = true
			_ = config.Save(s)
		}
		a.stopActiveLogWatch()
		// Re-point the announcement watcher at the new file.
		a.startAnnouncementWatch()
	}
	return a.logPath, nil
}

func (a *App) GetLogPath() string {
	return a.currentLogPath()
}

// AppVersion is the running build's version string — "vX.Y.Z" for a
// tagged release (ldflags -X main.Version), "dev" for a local build.
// Shown at the foot of the Settings screen.
func (a *App) AppVersion() string {
	return Version
}

// GameDirInfo is what the Settings screen renders after the officer picks
// their EverQuest folder: the folder itself, every character log found
// under it, and which one the app is now following (the most recently
// written — the character they're currently playing).
type GameDirInfo struct {
	GameDir      string                `json:"gameDir"`
	Logs         []eqlogs.CharacterLog `json:"logs"`
	ActivePath   string                `json:"activePath"`
	ActiveChar   string                `json:"activeChar"`
	ActiveServer string                `json:"activeServer"`
}

// SelectGameDir asks for the EverQuest install folder (or its Logs
// subfolder), then auto-detects the active character's log under it — the
// PQ-Companion-style flow. From here on the app follows character swaps on
// its own (startActiveLogWatch); the officer never re-picks a file when
// they change toons for a raid. Clears the manual-file flag SelectLogFile
// may have set.
func (a *App) SelectGameDir() (GameDirInfo, error) {
	dir, err := a.app.Dialog.OpenFile().
		SetTitle("Select your EverQuest folder").
		CanChooseFiles(false).
		CanChooseDirectories(true).
		PromptForSingleSelection()
	if err != nil {
		return GameDirInfo{}, err
	}
	if dir == "" {
		return a.gameDirInfo(), nil // cancelled — report current state
	}

	logs, err := eqlogs.Discover(dir)
	if err != nil {
		return GameDirInfo{}, fmt.Errorf("reading %s: %w", dir, err)
	}
	if len(logs) == 0 {
		return GameDirInfo{}, fmt.Errorf("no eqlog_<character>_<server>.txt files found under %s — pick your EverQuest folder or its Logs folder", dir)
	}

	s, err := config.Load()
	if err != nil {
		s = config.Settings{}
	}
	s.GameDir = dir
	s.ManualLogPath = false
	if active, ok := eqlogs.Active(logs); ok {
		s.LogPath = active.Path
		a.setLogPath(active.Path)
	}
	_ = config.Save(s)

	a.startActiveLogWatch()
	a.startAnnouncementWatch()
	return a.gameDirInfo(), nil
}

// DetectedLogs re-scans the configured game folder — backs the Settings
// character list's Refresh button. Empty (not an error) if no game folder
// is set yet.
func (a *App) DetectedLogs() (GameDirInfo, error) {
	s, err := config.Load()
	if err != nil || s.GameDir == "" {
		return GameDirInfo{Logs: []eqlogs.CharacterLog{}}, nil
	}
	if _, err := eqlogs.Discover(s.GameDir); err != nil {
		return GameDirInfo{}, err
	}
	return a.gameDirInfo(), nil
}

// gameDirInfo builds the current GameDirInfo from config + a fresh scan.
func (a *App) gameDirInfo() GameDirInfo {
	info := GameDirInfo{Logs: []eqlogs.CharacterLog{}}
	s, err := config.Load()
	if err != nil || s.GameDir == "" {
		return info
	}
	info.GameDir = s.GameDir
	logs, err := eqlogs.Discover(s.GameDir)
	if err != nil {
		return info
	}
	info.Logs = logs
	active := a.currentLogPath()
	for _, l := range logs {
		if l.Path == active {
			info.ActivePath = l.Path
			info.ActiveChar = l.Character
			info.ActiveServer = l.Server
		}
	}
	return info
}

// resolveActiveLog returns the most-recently-written character log under
// gameDir. Pure lookup, no state changes — callers decide whether to
// switch to it.
func (a *App) resolveActiveLog(gameDir string) (eqlogs.CharacterLog, bool) {
	logs, err := eqlogs.Discover(gameDir)
	if err != nil {
		return eqlogs.CharacterLog{}, false
	}
	return eqlogs.Active(logs)
}

// persistLogPath best-effort writes logPath back to config (so a swap the
// watcher made survives a restart), leaving every other field alone.
func (a *App) persistLogPath(path string) {
	if s, err := config.Load(); err == nil {
		s.LogPath = path
		_ = config.Save(s)
	}
}

func (a *App) GetSettings() (config.Settings, error) {
	return config.Load()
}

func (a *App) SaveSettings(apiKey string) error {
	s, err := config.Load()
	if err != nil {
		s = config.Settings{}
	}
	s.APIKey = apiKey
	return config.Save(s)
}

// SetSetupComplete records that the officer has finished (or dismissed)
// the first-run setup wizard, so it stops showing on launch. `false`
// re-arms it (Settings' "Run setup again" doesn't need this — it opens the
// wizard directly — but this keeps the flag honest if a caller wants to).
func (a *App) SetSetupComplete(done bool) error {
	s, err := config.Load()
	if err != nil {
		s = config.Settings{}
	}
	s.SetupComplete = done
	return config.Save(s)
}

// SetAutoDetectBids toggles the Bids-tab log watcher that auto-starts a
// round when the officer announces "<item> send tells" in chat. Persisted,
// and applied immediately (starts/stops the watcher this session too).
func (a *App) SetAutoDetectBids(enabled bool) error {
	s, err := config.Load()
	if err != nil {
		s = config.Settings{}
	}
	s.AutoDetectBids = &enabled
	if err := config.Save(s); err != nil {
		return err
	}
	if enabled {
		a.startAnnouncementWatch()
	} else {
		a.stopAnnouncementWatch()
	}
	return nil
}

// SetAnnouncementMatch switches how startAnnouncementWatch decides whether
// a detected candidate is really an item — config.AnnouncementMatchItemDB
// (the default: internal/items, with typo tolerance) or
// config.AnnouncementMatchLegacy (the original Capitalized-words structural
// check only, kept as a Settings fallback). Persisted, and restarts the
// watcher immediately so the new mode applies without a relaunch.
func (a *App) SetAnnouncementMatch(mode string) error {
	if mode != config.AnnouncementMatchItemDB && mode != config.AnnouncementMatchLegacy {
		return fmt.Errorf("unknown announcement-match mode %q", mode)
	}
	s, err := config.Load()
	if err != nil {
		s = config.Settings{}
	}
	s.AnnouncementMatch = mode
	if err := config.Save(s); err != nil {
		return err
	}
	a.startAnnouncementWatch()
	return nil
}

func (a *App) SetLogMaintenanceSettings(days int, targetMB int) error {
	if !config.ValidLogMaintenanceValues(days, targetMB) {
		return fmt.Errorf("retention must be %d-%d days and target must be %d-%d MB",
			config.MinLogRetentionDays, config.MaxLogRetentionDays, config.MinLogTargetMB, config.MaxLogTargetMB)
	}
	s, err := config.Load()
	if err != nil {
		return err
	}
	s.LogRetentionDays = days
	s.LogTargetMB = targetMB
	if err := config.Save(s); err != nil {
		return err
	}
	a.tailerMu.Lock()
	a.tailReadLimit = int64(targetMB) * 1024 * 1024
	if a.tailer != nil {
		_ = a.tailer.Close()
		a.tailer = logtail.New(a.logPath, a.tailReadLimit)
	}
	a.tailerMu.Unlock()
	return nil
}

// FetchGuildSettings does a live re-fetch of the site's leader-tunable
// EPGP settings and updates the in-memory cache startup() seeded — "fetch
// at startup and re-validate at submit" (PLAN.md §4i, task 1.6). Nothing
// calls this before a submit yet (there's no threshold to check against
// until task 4.4's minimum-attendance pre-check lands), but the Settings
// tab calls it to show the officer the guild's current numbers, and it's
// the hook 4.4 attaches to rather than trusting a settings snapshot that
// might be from hours ago.
func (a *App) FetchGuildSettings() (officerapi.Settings, error) {
	client, err := a.officerClient()
	if err != nil {
		return officerapi.Settings{}, err
	}
	settings, err := client.FetchSettings(a.ctx)
	if err != nil {
		return officerapi.Settings{}, err
	}
	a.settings = settings
	return settings, nil
}

// OpenAppKeyPage opens the site's app-key generation page in the
// officer's default browser, so getting set up is "click this, paste the
// key back in" rather than typing a URL by hand.
func (a *App) OpenAppKeyPage() {
	_ = a.app.Browser.OpenURL(officerapi.ServerURL + "/epgp/app-key")
}

// --- Updates ---

// UpdateInfo wraps the built-in updater's Check result into what the
// startup "you're on an old build" banner (App.tsx) needs — mirrors the
// Phase 7 updatecheck.Info shape so the frontend didn't need reworking
// past its import path.
type UpdateInfo struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	Available bool   `json:"available"`
	URL       string `json:"url"`
}

// CheckForUpdate compares this build's embedded Version against the
// repo's latest GitHub release, for the startup "you're on an old build"
// banner. Errors here (no network, GitHub unreachable) are non-fatal to
// the rest of the app — the frontend just skips showing a banner. An
// unversioned "dev" build never reports an update available — there's
// nothing meaningful to compare a local build against.
func (a *App) CheckForUpdate() (UpdateInfo, error) {
	info := UpdateInfo{Current: Version}
	if Version == "" || Version == "dev" {
		return info, nil
	}

	rel, err := a.app.Updater.Check(a.ctx)
	if err != nil {
		return info, err
	}
	if rel == nil {
		return info, nil
	}

	url, _ := rel.Metadata["github.release.htmlURL"].(string)
	info.Available = true
	info.Latest = rel.Version
	info.URL = url
	return info, nil
}

// OpenReleasePage opens a GitHub release page (from CheckForUpdate's
// Info.URL) in the officer's default browser, same pattern as
// OpenAppKeyPage. Kept as a fallback next to InstallUpdate — if the
// automatic swap fails (e.g. no write permission to the install
// directory), the officer can still download and run the new exe by
// hand.
func (a *App) OpenReleasePage(url string) {
	if url == "" {
		return
	}
	_ = a.app.Browser.OpenURL(url)
}

// InstallUpdate downloads and verifies the release CheckForUpdate already
// found (DownloadAndInstall — digest checked before anything is staged,
// same "verify before swapping anything in" guarantee Phase 7.2 had), then
// Restart spawns a helper process to swap the staged download into place
// and relaunch, quitting this process itself. Config lives outside the
// binary (os.UserConfigDir(), PLAN.md §7 Phase 7.3) so the swap can't
// touch the officer's saved API key or log path.
func (a *App) InstallUpdate() error {
	if err := a.app.Updater.DownloadAndInstall(a.ctx); err != nil {
		return err
	}
	return a.app.Updater.Restart(a.ctx)
}

func (a *App) officerClient() (*officerapi.Client, error) {
	s, err := config.Load()
	if err != nil {
		return nil, err
	}
	if s.APIKey == "" {
		return nil, errors.New("paste your API key into Settings first")
	}
	return officerapi.New(s.APIKey), nil
}

// TestConnection confirms the saved API key actually works by pulling the
// roster (the same call the Attendance/Bids submit buttons eventually
// validate names against) — the Settings screen's "did I set this up
// right" check.
func (a *App) TestConnection() (int, error) {
	client, err := a.officerClient()
	if err != nil {
		return 0, err
	}
	characters, err := client.FetchCharacters(a.ctx)
	if err != nil {
		return 0, err
	}
	return len(characters), nil
}

// FetchKnownItems backs the Bids item-name field's autocomplete — every
// item_name the site's gp_ledger has ever charged GP for (see
// /api/officer/items). There's no separate items catalog; typing a new
// item just means it'll suggest itself for the next officer once this
// bid is submitted.
func (a *App) FetchKnownItems() ([]string, error) {
	client, err := a.officerClient()
	if err != nil {
		return nil, err
	}
	return client.FetchItems(a.ctx)
}

// FetchRoster backs the Main-character and Priority columns on both the
// Attendance and Bids tables — the frontend fetches this once and
// resolves each editable row's name against it live (client-side), so a
// typo'd name fixed in the table updates its Main/Priority immediately
// without another round trip.
func (a *App) FetchRoster() ([]officerapi.Character, error) {
	client, err := a.officerClient()
	if err != nil {
		return nil, err
	}
	return client.FetchCharacters(a.ctx)
}

// LinkCharacter resolves an Attendance/Bids "no match" name against the
// site roster: pass mainCharacterID to attach it as a new alt of that
// main, or nil to add it as a brand-new main. The returned Character gets
// merged into the frontend's already-fetched roster so the row resolves
// immediately, without a full FetchRoster round trip.
func (a *App) LinkCharacter(name string, mainCharacterID *int) (officerapi.Character, error) {
	client, err := a.officerClient()
	if err != nil {
		return officerapi.Character{}, err
	}
	return client.CreateCharacter(a.ctx, officerapi.CreateCharacterRequest{Name: name, MainCharacterID: mainCharacterID})
}

// --- Manual Entry ---

// PointValues wraps FetchPointValues' two lists into one Wails-friendly
// return — Wails bindings only carry a single value plus a trailing
// error, so a bare (ep, gp, error) signature silently drops gp from the
// generated TS binding.
type PointValues struct {
	EP []officerapi.PointValue `json:"ep"`
	GP []officerapi.PointValue `json:"gp"`
}

func (a *App) FetchPointValues() (PointValues, error) {
	client, err := a.officerClient()
	if err != nil {
		return PointValues{}, err
	}
	ep, gp, err := client.FetchPointValues(a.ctx)
	return PointValues{EP: ep, GP: gp}, err
}

func (a *App) SubmitManualEntry(req officerapi.ManualEntryRequest) (officerapi.ManualEntryResponse, error) {
	client, err := a.officerClient()
	if err != nil {
		return officerapi.ManualEntryResponse{}, err
	}
	return client.SubmitManualEntry(a.ctx, req)
}

// PreviewEpCap shows, before submit, which awards the site's per-cycle EP
// cap will reduce — feeds the confirm dialogs' "+30 instead of 50" lines.
// Read-only; the frontend treats an error (older site, offline) as "no
// preview" and still lets the officer submit.
func (a *App) PreviewEpCap(items []officerapi.EpCapPreviewRequest) ([]officerapi.EpCapPreviewItem, error) {
	client, err := a.officerClient()
	if err != nil {
		return []officerapi.EpCapPreviewItem{}, err
	}
	return client.PreviewEpCap(a.ctx, items)
}

// SubmitManualBid records a bid round the parser never captured — a tell
// missed, or the app not running when the item dropped. It sends the same
// payload SubmitBids does, but stamps every entry with the officer-supplied
// occurredAt and runs none of the live-round bookkeeping
// (roundItem/stopLiveBidPush) — there was no live round. Goes through
// SubmitBidsChecked, so an item already recorded near this time comes back
// as resp.Duplicate (with a message) rather than an error; the frontend
// then offers "Record anyway", which resubmits with confirmDuplicate=true.
func (a *App) SubmitManualBid(itemName, occurredAt, note string, entries []officerapi.BidEntry, confirmDuplicate bool) (officerapi.BidsResponse, error) {
	client, err := a.officerClient()
	if err != nil {
		return officerapi.BidsResponse{}, err
	}
	stamped := make([]officerapi.BidEntry, len(entries))
	for i, e := range entries {
		e.OccurredAt = occurredAt
		stamped[i] = e
	}
	return client.SubmitBidsChecked(a.ctx, officerapi.BidsRequest{
		ItemName:         itemName,
		Entries:          stamped,
		Note:             note,
		ConfirmDuplicate: confirmDuplicate,
	})
}

// --- Browse ---

// LedgerPage wraps FetchLedger's (rows, hasNext) pair into one
// Wails-friendly return — same reason as PointValues above.
type LedgerPage struct {
	Rows    []officerapi.LedgerRow `json:"rows"`
	HasNext bool                   `json:"hasNext"`
}

func (a *App) FetchLedger(kind string, query string, page int) (LedgerPage, error) {
	client, err := a.officerClient()
	if err != nil {
		return LedgerPage{}, err
	}
	rows, hasNext, err := client.FetchLedger(a.ctx, kind, query, page)
	return LedgerPage{Rows: rows, HasNext: hasNext}, err
}

func (a *App) FetchTotals(query string) ([]officerapi.TotalsRow, error) {
	client, err := a.officerClient()
	if err != nil {
		return nil, err
	}
	return client.FetchTotals(a.ctx, query)
}

// --- Guild Bank (PLAN.md §9/§11 Phase 8.4; per-item designation, bag-move
// detection, and the currency purge added 2026-09-25 after officer
// feedback) ---
//
// This section is the only place that turns a Zeal inventory export into
// something the site's guild bank sees. The rule that "personal items are
// never uploaded" is enforced twice, independently: here (BuildSyncRows
// only ever includes a container/slot the officer has actually flagged
// guild on the website) and again on the server (validateSyncPayload
// re-checks every row against the live designation config) — this side is
// a convenience, not the guarantee.

// BankItem is one item inside a BankContainer, JSON-shaped for the
// frontend (mirrors bankexport.SlotItem). Guild is this item's OWN
// effective flag — true either because the whole container is flagged
// (BankContainer.Guild) or because this specific slot is individually
// flagged (2026-09-25: finer-grained per-item designation, for a bag
// whose guild items are spread among personal ones).
type BankItem struct {
	SlotIndex int    `json:"slotIndex"`
	Category  string `json:"category"`
	ItemName  string `json:"itemName"`
	ItemID    int    `json:"itemId"`
	Quantity  int    `json:"quantity"`
	Guild     bool   `json:"guild"`
}

// BankContainer is one top-level bag/bank slot, with Guild reflecting
// whether the WHOLE container is currently flagged on the website — the
// bag-level checkbox the Guild Bank tab renders. A container can also
// have some items individually flagged without Guild being true; see
// BankItem.Guild.
type BankContainer struct {
	Container string     `json:"container"`
	Kind      string     `json:"kind"`
	Number    int        `json:"number"`
	BagName   string     `json:"bagName"`
	BagItemID int        `json:"bagItemId"`
	Capacity  int        `json:"capacity"`
	Loose     bool       `json:"loose"`
	Items     []BankItem `json:"items"`
	Guild     bool       `json:"guild"`
}

type BankEquipped struct {
	Location string `json:"location"`
	ItemName string `json:"itemName"`
}

// BankMoveCandidate is one plausible match for where a moved bag/item
// ended up (mirrors bankexport.MoveCandidate).
type BankMoveCandidate struct {
	Container string `json:"container"`
	SlotIndex int    `json:"slotIndex"`
}

// BankMoveWarning is one designated position whose current occupant
// doesn't match what was expected — mirrors bankexport.MoveWarning. See
// that package's own doc comment for how this is detected and the status
// artifact linked from CLAUDE.md for the design rationale. A character
// with any unresolved warning is left out of a sync entirely (see
// buildBankSyncHolders) until the officer resolves it via ResolveBankMove.
type BankMoveWarning struct {
	Container          string              `json:"container"`
	SlotIndex          int                 `json:"slotIndex"`
	ExpectedItemID     int                 `json:"expectedItemId"`
	ExpectedItemName   string              `json:"expectedItemName"`
	FoundItemID        int                 `json:"foundItemId"`
	FoundItemName      string              `json:"foundItemName"`
	HasSuggestion      bool                `json:"hasSuggestion"`
	SuggestedContainer string              `json:"suggestedContainer"`
	SuggestedSlotIndex int                 `json:"suggestedSlotIndex"`
	Candidates         []BankMoveCandidate `json:"candidates"`
}

// BankCharacterExport is one discovered export file, parsed and matched
// against the roster + the site's current designation config.
type BankCharacterExport struct {
	Character  string          `json:"character"`
	SourceFile string          `json:"sourceFile"`
	ExportedAt string          `json:"exportedAt"`
	Equipped   []BankEquipped  `json:"equipped"`
	Bags       []BankContainer `json:"bags"`
	Bank       []BankContainer `json:"bank"`
	SharedBank []BankContainer `json:"sharedBank"`
	// RosterCharacterID is nil when no roster character matches this
	// export's filename — the Guild Bank tab offers "Create mule" for
	// these instead of showing containers to toggle.
	RosterCharacterID *int   `json:"rosterCharacterId"`
	RosterCharType    string `json:"rosterCharType"`
	// SharedBankAlsoFlaggedOn names the officer's OTHER characters whose
	// export shows this same (non-empty) Shared Bank with Shared Bank slots
	// flagged guild too — i.e. two characters on one EQ login both set to
	// upload it, which would count every item twice. Empty normally. While
	// non-empty this character is left out of a sync until one side's
	// Shared Bank flags are cleared (see sharedBankConflicts).
	SharedBankAlsoFlaggedOn []string                   `json:"sharedBankAlsoFlaggedOn"`
	LastImport              *officerapi.BankImportInfo `json:"lastImport"`
	// MoveWarnings is every detected bag/item move for this character —
	// empty when nothing looks moved. A non-empty list blocks this
	// character from Preview/Submit Sync until each one is resolved.
	MoveWarnings []BankMoveWarning `json:"moveWarnings"`
}

type GuildBankState struct {
	GameDir string                `json:"gameDir"`
	Exports []BankCharacterExport `json:"exports"`
	// Unmatched names a real export was found for but no roster character
	// matches — surfaced separately so the UI can offer "Create mule"
	// without cluttering Exports with an entry that has nothing to toggle.
	UnmatchedCharacters []string `json:"unmatchedCharacters"`
}

// bankScanContext is what every Guild Bank operation needs: the exports on
// disk, the roster (by lowercased name), and the site's current designation
// config. Centralized so ScanGuildBank and buildBankSyncHolders resolve
// everything the same way.
type bankScanContext struct {
	files        []bankexport.ExportFile
	rosterByName map[string]officerapi.Character
	cfg          officerapi.BankConfig
}

func (a *App) loadBankScanContext(client *officerapi.Client, gameDir string) (bankScanContext, error) {
	files, err := bankexport.Discover(gameDir)
	if err != nil {
		return bankScanContext{}, err
	}

	roster, err := client.FetchCharacters(a.ctx)
	if err != nil {
		return bankScanContext{}, err
	}
	rosterByName := make(map[string]officerapi.Character, len(roster))
	for _, c := range roster {
		rosterByName[strings.ToLower(c.Name)] = c
	}

	cfg, err := client.FetchBankConfig(a.ctx)
	if err != nil {
		return bankScanContext{}, err
	}
	return bankScanContext{files: files, rosterByName: rosterByName, cfg: cfg}, nil
}

// flagsSharedBank reports whether any SharedBank position is flagged guild.
func (ds designationSets) flagsSharedBank() bool {
	for _, d := range ds.designated {
		if strings.HasPrefix(d.Container, "SharedBank") {
			return true
		}
	}
	return false
}

// sharedBankEntry is one of the officer's own characters for the duplicate
// Shared Bank check: its name, its export's SharedBank fingerprint ("" when
// empty) and whether any of its SharedBank slots are flagged guild.
type sharedBankEntry struct {
	name        string
	fingerprint string
	flagged     bool
}

// sharedBankConflicts finds characters on one EQ login that are BOTH set to
// upload its Shared Bank. The Shared Bank belongs to the login, so every
// character on it exports identical SharedBank contents — two such
// characters with SharedBank flags would sync every item twice. Keyed by
// character name; the value is the other character(s) it clashes with.
// An empty SharedBank (fingerprint "") never clashes: there's nothing to
// double-count, and every empty bank would otherwise "match".
func sharedBankConflicts(entries []sharedBankEntry) map[string][]string {
	byFingerprint := map[string][]string{}
	for _, e := range entries {
		if e.flagged && e.fingerprint != "" {
			byFingerprint[e.fingerprint] = append(byFingerprint[e.fingerprint], e.name)
		}
	}
	out := map[string][]string{}
	for _, names := range byFingerprint {
		if len(names) < 2 {
			continue
		}
		sort.Strings(names)
		for _, name := range names {
			others := []string{}
			for _, other := range names {
				if other != name {
					others = append(others, other)
				}
			}
			out[name] = others
		}
	}
	return out
}

// designationSets splits one owner's flagged positions (as the server
// returns them) into the two shapes the rest of this file needs: whole
// (container -> true if slotIndex 0 is flagged — "the whole bag"), sub
// (container -> slotIndex -> true — an individual item), and designated
// (every DesignatedSlot, for bankexport.DetectMoves).
type designationSets struct {
	whole      map[string]bool
	sub        map[string]map[int]bool
	designated []bankexport.DesignatedSlot
}

func designationSetsFor(byMap map[string][]officerapi.DesignationSlot, key int) designationSets {
	ds := designationSets{whole: map[string]bool{}, sub: map[string]map[int]bool{}}
	for _, slot := range byMap[strconv.Itoa(key)] {
		ds.designated = append(ds.designated, bankexport.DesignatedSlot{
			Container:        slot.Container,
			SlotIndex:        slot.SlotIndex,
			ExpectedItemID:   slot.ExpectedItemID,
			ExpectedItemName: slot.ExpectedItemName,
		})
		if slot.SlotIndex == 0 {
			ds.whole[slot.Container] = true
			continue
		}
		if ds.sub[slot.Container] == nil {
			ds.sub[slot.Container] = map[int]bool{}
		}
		ds.sub[slot.Container][slot.SlotIndex] = true
	}
	return ds
}

func toBankItems(items []bankexport.SlotItem, container string, ds designationSets) []BankItem {
	out := make([]BankItem, len(items))
	whole := ds.whole[container]
	for i, it := range items {
		out[i] = BankItem{
			SlotIndex: it.SlotIndex,
			Category:  string(it.Category),
			ItemName:  it.ItemName,
			ItemID:    it.ItemID,
			Quantity:  it.Quantity,
			Guild:     whole || ds.sub[container][it.SlotIndex],
		}
	}
	return out
}

func toBankContainers(containers []bankexport.Container, ds designationSets) []BankContainer {
	out := make([]BankContainer, len(containers))
	for i, c := range containers {
		out[i] = BankContainer{
			Container: c.Container,
			Kind:      string(c.Kind),
			Number:    c.Number,
			BagName:   c.BagName,
			BagItemID: c.BagItemID,
			Capacity:  c.Capacity,
			Loose:     c.Loose,
			Items:     toBankItems(c.Items, c.Container, ds),
			Guild:     ds.whole[c.Container],
		}
	}
	return out
}

func toBankMoveWarnings(warnings []bankexport.MoveWarning) []BankMoveWarning {
	out := make([]BankMoveWarning, len(warnings))
	for i, w := range warnings {
		candidates := make([]BankMoveCandidate, len(w.Candidates))
		for j, c := range w.Candidates {
			candidates[j] = BankMoveCandidate{Container: c.Container, SlotIndex: c.SlotIndex}
		}
		out[i] = BankMoveWarning{
			Container:          w.Container,
			SlotIndex:          w.SlotIndex,
			ExpectedItemID:     w.ExpectedItemID,
			ExpectedItemName:   w.ExpectedItemName,
			FoundItemID:        w.FoundItemID,
			FoundItemName:      w.FoundItemName,
			HasSuggestion:      w.HasSuggestion,
			SuggestedContainer: w.SuggestedContainer,
			SuggestedSlotIndex: w.SuggestedSlotIndex,
			Candidates:         candidates,
		}
	}
	return out
}

// ScanGuildBank discovers every Zeal inventory export in the configured
// EverQuest folder, parses each, and matches it against the roster and
// the site's current guild/personal designations — everything the Guild
// Bank tab needs to render, including any detected bag/item moves. Never
// caches between calls: a fresh scan is cheap (local files + two small
// API calls) and always reflects the latest export off disk and the
// latest designations another officer may have just saved.
func (a *App) ScanGuildBank() (GuildBankState, error) {
	s, err := config.Load()
	if err != nil {
		return GuildBankState{}, err
	}
	if s.GameDir == "" {
		return GuildBankState{}, errors.New("set your EverQuest folder in Settings first")
	}
	client, err := a.officerClient()
	if err != nil {
		return GuildBankState{}, err
	}

	sc, err := a.loadBankScanContext(client, s.GameDir)
	if err != nil {
		return GuildBankState{}, err
	}

	exports := make([]BankCharacterExport, 0, len(sc.files))
	unmatched := []string{}
	sharedEntries := []sharedBankEntry{}

	for _, f := range sc.files {
		exp, parseErr := bankexport.ParseExport(f.Path)
		if parseErr != nil {
			continue // an unreadable/corrupt export shouldn't fail the whole scan
		}
		inv := bankexport.BuildInventory(exp)
		fp := bankexport.SharedBankFingerprint(exp)

		rc, matched := sc.rosterByName[strings.ToLower(inv.Character)]
		if !matched {
			unmatched = append(unmatched, inv.Character)
			continue
		}

		ds := designationSetsFor(sc.cfg.Designations, rc.ID)
		sharedEntries = append(sharedEntries, sharedBankEntry{name: inv.Character, fingerprint: fp, flagged: ds.flagsSharedBank()})

		var lastImport *officerapi.BankImportInfo
		if info, ok := sc.cfg.LastImports[strconv.Itoa(rc.ID)]; ok {
			li := info
			lastImport = &li
		}

		allDesignated := ds.designated
		warnings := bankexport.DetectMoves(inv, allDesignated)

		exports = append(exports, BankCharacterExport{
			Character:               inv.Character,
			SourceFile:              filepath.Base(f.Path),
			ExportedAt:              f.ModifiedAt.Format(time.RFC3339),
			Equipped:                toBankEquipped(inv.Equipped),
			Bags:                    toBankContainers(inv.Bags, ds),
			Bank:                    toBankContainers(inv.Bank, ds),
			SharedBank:              toBankContainers(inv.SharedBank, ds),
			RosterCharacterID:       &rc.ID,
			RosterCharType:          rc.CharType,
			SharedBankAlsoFlaggedOn: []string{},
			LastImport:              lastImport,
			MoveWarnings:            toBankMoveWarnings(warnings),
		})
	}

	conflicts := sharedBankConflicts(sharedEntries)
	for i := range exports {
		if others, ok := conflicts[exports[i].Character]; ok {
			exports[i].SharedBankAlsoFlaggedOn = others
		}
	}
	sort.Slice(exports, func(i, j int) bool { return exports[i].Character < exports[j].Character })
	sort.Strings(unmatched)

	return GuildBankState{
		GameDir:             s.GameDir,
		Exports:             exports,
		UnmatchedCharacters: unmatched,
	}, nil
}

func toBankEquipped(items []bankexport.EquippedItem) []BankEquipped {
	out := make([]BankEquipped, len(items))
	for i, it := range items {
		out[i] = BankEquipped{Location: it.Location, ItemName: it.ItemName}
	}
	return out
}

// ToggleBankContainer flags/unflags an ENTIRE top-level container (the bag
// and everything in it) — a General/Bank slot or a SharedBank slot, always
// on one character. expectedItemID/expectedItemName seed the
// move-detection baseline immediately from the current scan when flagging
// on, rather than waiting for the first sync to set it.
func (a *App) ToggleBankContainer(characterID int, container string, guild bool, expectedItemID int, expectedItemName string) error {
	client, err := a.officerClient()
	if err != nil {
		return err
	}
	if guild {
		add := []officerapi.DesignationSlot{{Container: container, SlotIndex: 0, ExpectedItemID: expectedItemID, ExpectedItemName: expectedItemName}}
		return client.UpdateBankDesignations(a.ctx, characterID, nil, add, nil)
	}
	remove := []officerapi.RemoveSlot{{Container: container, SlotIndex: 0}}
	return client.UpdateBankDesignations(a.ctx, characterID, nil, nil, remove)
}

// ToggleBankItem flags/unflags ONE item inside a bag — finer-grained than
// ToggleBankContainer (2026-09-25 officer feedback: "the ability to check
// off the individual items within each bag in case things are spread
// around"). Same argument shape as ToggleBankContainer.
func (a *App) ToggleBankItem(characterID int, container string, slotIndex int, guild bool, itemID int, itemName string) error {
	client, err := a.officerClient()
	if err != nil {
		return err
	}
	if guild {
		add := []officerapi.DesignationSlot{{Container: container, SlotIndex: slotIndex, ExpectedItemID: itemID, ExpectedItemName: itemName}}
		return client.UpdateBankDesignations(a.ctx, characterID, nil, add, nil)
	}
	remove := []officerapi.RemoveSlot{{Container: container, SlotIndex: slotIndex}}
	return client.UpdateBankDesignations(a.ctx, characterID, nil, nil, remove)
}

// BankSlotSeed is one position (a whole container, SlotIndex 0, or one
// item inside a bag, SlotIndex 1..N) to flag guild as part of an atomic
// add+remove update — see UpdateBankSlotFlags.
type BankSlotSeed struct {
	Container        string `json:"container"`
	SlotIndex        int    `json:"slotIndex"`
	ExpectedItemID   int    `json:"expectedItemId"`
	ExpectedItemName string `json:"expectedItemName"`
}

// BankRemoveSlot is one position to unflag as part of an atomic add+remove
// update — see UpdateBankSlotFlags.
type BankRemoveSlot struct {
	Container string `json:"container"`
	SlotIndex int    `json:"slotIndex"`
}

// UpdateBankSlotFlags applies an add+remove of guild designations in one
// call — used where unflagging/flagging a single position must
// simultaneously touch others so nothing silently loses its flag:
//   - Unchecking one item inside a whole-container-flagged bag: removes
//     the container's SlotIndex-0 flag and adds an individual flag for
//     every OTHER item in the bag, so they stay flagged while only the
//     unchecked one comes off.
//   - Checking the last unflagged item in a bag (every item now
//     individually flagged): removes each item's individual flag and adds
//     one SlotIndex-0 whole-container flag instead, collapsing back to the
//     simpler form.
//
// Same argument shape as ToggleBankContainer/ToggleBankItem.
func (a *App) UpdateBankSlotFlags(characterID int, add []BankSlotSeed, remove []BankRemoveSlot) error {
	client, err := a.officerClient()
	if err != nil {
		return err
	}
	addSlots := make([]officerapi.DesignationSlot, len(add))
	for i, s := range add {
		addSlots[i] = officerapi.DesignationSlot{Container: s.Container, SlotIndex: s.SlotIndex, ExpectedItemID: s.ExpectedItemID, ExpectedItemName: s.ExpectedItemName}
	}
	removeSlots := make([]officerapi.RemoveSlot, len(remove))
	for i, r := range remove {
		removeSlots[i] = officerapi.RemoveSlot{Container: r.Container, SlotIndex: r.SlotIndex}
	}
	return client.UpdateBankDesignations(a.ctx, characterID, nil, addSlots, removeSlots)
}

// BankContainerSeed is one container to flag guild in bulk, carrying its
// current occupant along so the baseline is seeded immediately (see
// ToggleBankContainer).
type BankContainerSeed struct {
	Container        string `json:"container"`
	ExpectedItemID   int    `json:"expectedItemId"`
	ExpectedItemName string `json:"expectedItemName"`
}

// MarkAllContainersGuild flags every listed container at once — "Mark all
// Bank slots guild" / "Mark all Bags guild". Always uses add, never a
// wholesale replace, so existing flags for OTHER containers (any kind,
// any sub-item flags) are left alone — this is what fixes the
// pre-2026-09-25 bug where a full-set replace silently dropped a flag on
// a container missing from the current scan (e.g. a moved bag's now-empty
// old slot).
func (a *App) MarkAllContainersGuild(characterID int, containers []BankContainerSeed) error {
	client, err := a.officerClient()
	if err != nil {
		return err
	}
	add := make([]officerapi.DesignationSlot, len(containers))
	for i, c := range containers {
		add[i] = officerapi.DesignationSlot{Container: c.Container, SlotIndex: 0, ExpectedItemID: c.ExpectedItemID, ExpectedItemName: c.ExpectedItemName}
	}
	return client.UpdateBankDesignations(a.ctx, characterID, nil, add, nil)
}

// ClearAllBankDesignations wholesale-clears a character's designations — the
// one bulk action that's a real "replace with nothing" rather than
// add/remove, since "clear everything" has no "leave other flags alone"
// nuance to preserve.
func (a *App) ClearAllBankDesignations(characterID int) error {
	client, err := a.officerClient()
	if err != nil {
		return err
	}
	empty := []officerapi.DesignationSlot{}
	return client.UpdateBankDesignations(a.ctx, characterID, &empty, nil, nil)
}

// ResolveBankMoveInput describes what to do about one detected bag/item
// move — see internal/bankexport/moves.go's own doc comment for how a
// warning is found in the first place, and BankMoveWarning for the shape
// ScanGuildBank returns. ExpectedItemID/ExpectedItemName and
// FoundItemID/FoundItemName should both come from that same warning,
// unchanged — they mean different things and "move" got this wrong until
// a real click-through session (2026-09-25) caught it: Expected is the
// identity being CHASED (what the flag is actually tracking, e.g. "Deluxe
// Toolbox"), Found is what's sitting at the OLD, now-abandoned position
// (e.g. a different bag that happens to be there now, or nothing). A
// "move" needs Expected as the new position's baseline — Found belongs to
// a slot this action is walking away from, and seeding the new position
// with it would silently start tracking the wrong item.
type ResolveBankMoveInput struct {
	CharacterID      int    `json:"characterId"`
	Container        string `json:"container"`
	SlotIndex        int    `json:"slotIndex"`
	Action           string `json:"action"` // "move" | "keep" | "unflag"
	TargetContainer  string `json:"targetContainer"`
	TargetSlotIndex  int    `json:"targetSlotIndex"`
	ExpectedItemID   int    `json:"expectedItemId"`
	ExpectedItemName string `json:"expectedItemName"`
	FoundItemID      int    `json:"foundItemId"`
	FoundItemName    string `json:"foundItemName"`
}

// ResolveBankMove acts on one warning ScanGuildBank surfaced: "move" the
// flag to where the bag/item was found (TargetContainer/TargetSlotIndex —
// the warning's own SuggestedContainer/SuggestedSlotIndex, or an officer's
// manual pick among Candidates), carrying the CHASED identity
// (ExpectedItemID/Name) forward as the new position's baseline; "keep" the
// flag where it is and accept the CURRENT occupant there
// (FoundItemID/Name) as the new expected baseline (the officer decided
// this position is correct as-is); or "unflag" it entirely. All three are
// one remove-then-add designations call — the same call the checkbox
// toggles use — so a warning is always resolved through the ordinary
// designation path, never a special one.
func (a *App) ResolveBankMove(input ResolveBankMoveInput) error {
	client, err := a.officerClient()
	if err != nil {
		return err
	}

	remove := []officerapi.RemoveSlot{{Container: input.Container, SlotIndex: input.SlotIndex}}
	var add []officerapi.DesignationSlot
	switch input.Action {
	case "unflag":
		// remove only
	case "keep":
		add = []officerapi.DesignationSlot{{Container: input.Container, SlotIndex: input.SlotIndex, ExpectedItemID: input.FoundItemID, ExpectedItemName: input.FoundItemName}}
	case "move":
		if input.TargetContainer == "" {
			return errors.New("no target position given")
		}
		add = []officerapi.DesignationSlot{{Container: input.TargetContainer, SlotIndex: input.TargetSlotIndex, ExpectedItemID: input.ExpectedItemID, ExpectedItemName: input.ExpectedItemName}}
	default:
		return fmt.Errorf("unknown action %q", input.Action)
	}

	return client.UpdateBankDesignations(a.ctx, input.CharacterID, nil, add, remove)
}

// CreateBankMule creates a brand-new mule character, attached to the
// calling officer's own account server-side — for an export whose
// filename matches no roster character yet.
func (a *App) CreateBankMule(name string) (officerapi.Character, error) {
	client, err := a.officerClient()
	if err != nil {
		return officerapi.Character{}, err
	}
	return client.CreateCharacter(a.ctx, officerapi.CreateCharacterRequest{Name: name, CharType: "mule"})
}

// bankSyncBuild is buildBankSyncHolders' result: the holders actually
// ready to sync, plus every character left out because it still has an
// unresolved move warning.
type bankSyncBuild struct {
	holders []officerapi.BankSyncHolder
	blocked []BankSyncBlocked
}

// BankSyncBlocked is one character excluded from a sync: it still has
// unresolved bag/item-move warnings (Warnings > 0, see ResolveBankMove), or
// its Shared Bank is also flagged on SharedBankAlsoFlaggedOn — another of
// the officer's characters on the same EQ login (see sharedBankConflicts).
type BankSyncBlocked struct {
	Character               string   `json:"character"`
	Warnings                int      `json:"warnings"`
	SharedBankAlsoFlaggedOn []string `json:"sharedBankAlsoFlaggedOn"`
}

// occupantsFor resolves what currently sits at every one of a character's
// designated positions, for the sync payload's Occupants field — this is
// what lets the server refresh each designation's expected_* baseline on
// every real sync (src/lib/bank/sync.ts's applySync), independent of
// whether that position's contents were actually included in Rows (a
// designation's own bag, at slotIndex 0, never is — only its contents
// are).
func occupantsFor(inv *bankexport.Inventory, designated []bankexport.DesignatedSlot) []officerapi.SyncedOccupant {
	occupants := []officerapi.SyncedOccupant{}
	for _, d := range designated {
		id, name, found := bankexport.FindOccupant(inv, d.Container, d.SlotIndex)
		if !found {
			continue // nothing there right now — leave the prior baseline as-is, so a reappearing bag elsewhere still gets flagged as moved
		}
		occupants = append(occupants, officerapi.SyncedOccupant{Container: d.Container, SlotIndex: d.SlotIndex, ItemID: id, ItemName: name})
	}
	return occupants
}

// buildBankSyncHolders is the ONLY path that turns a scan into an upload
// payload — shared by PreviewBankSync and SubmitBankSync so a preview and
// the sync it previews can never build different rows. Every roster-
// matched export becomes a holder, even one with zero guild-flagged
// containers right now (so clearing every flag on a previously-synced
// character still reaches the server and empties it there, rather than
// silently leaving stale rows behind) — EXCEPT a character with an
// unresolved bag/item-move warning, which is left out of the sync
// entirely until the officer resolves it (see BankSyncBlocked / the
// "detect + suggest + block" design, 2026-09-25).
func (a *App) buildBankSyncHolders(client *officerapi.Client, gameDir string) (bankSyncBuild, error) {
	sc, err := a.loadBankScanContext(client, gameDir)
	if err != nil {
		return bankSyncBuild{}, err
	}

	type parsed struct {
		file bankexport.ExportFile
		rc   officerapi.Character
		inv  *bankexport.Inventory
		ds   designationSets
	}
	all := []parsed{}
	sharedEntries := []sharedBankEntry{}
	for _, f := range sc.files {
		rc, matched := sc.rosterByName[strings.ToLower(f.Character)]
		if !matched {
			continue
		}
		exp, parseErr := bankexport.ParseExport(f.Path)
		if parseErr != nil {
			continue
		}
		ds := designationSetsFor(sc.cfg.Designations, rc.ID)
		all = append(all, parsed{file: f, rc: rc, inv: bankexport.BuildInventory(exp), ds: ds})
		sharedEntries = append(sharedEntries, sharedBankEntry{name: f.Character, fingerprint: bankexport.SharedBankFingerprint(exp), flagged: ds.flagsSharedBank()})
	}
	conflicts := sharedBankConflicts(sharedEntries)

	build := bankSyncBuild{holders: []officerapi.BankSyncHolder{}, blocked: []BankSyncBlocked{}}
	for _, p := range all {
		f, rc, inv, merged := p.file, p.rc, p.inv, p.ds

		warnings := bankexport.DetectMoves(inv, merged.designated)
		others := conflicts[f.Character]
		if len(warnings) > 0 || len(others) > 0 {
			if others == nil {
				others = []string{}
			}
			build.blocked = append(build.blocked, BankSyncBlocked{Character: f.Character, Warnings: len(warnings), SharedBankAlsoFlaggedOn: others})
			continue
		}
		includeShared := merged.flagsSharedBank()

		rows := bankexport.BuildSyncRows(inv, merged.whole, merged.sub, includeShared)
		syncRows := make([]officerapi.BankSyncRow, len(rows))
		for i, r := range rows {
			syncRows[i] = officerapi.BankSyncRow{
				Container: r.Container,
				SlotIndex: r.SlotIndex,
				Category:  string(r.Category),
				ItemName:  r.ItemName,
				ItemID:    r.ItemID,
				Quantity:  r.Quantity,
			}
		}

		build.holders = append(build.holders, officerapi.BankSyncHolder{
			CharacterID:       rc.ID,
			SourceFile:        filepath.Base(f.Path),
			ReportsSharedBank: includeShared,
			Rows:              syncRows,
			Occupants:         occupantsFor(inv, merged.designated),
		})
	}
	return build, nil
}

// BankSyncResult wraps both return values PreviewBankSync/SubmitBankSync
// need into one struct — a Wails-bound method only carries one return
// value plus a trailing error (see CLAUDE.md's own gotcha about this).
type BankSyncResult struct {
	Diffs   []officerapi.BankSyncDiff `json:"diffs"`
	Blocked []BankSyncBlocked         `json:"blocked"`
}

func (a *App) runBankSync(dryRun bool) (BankSyncResult, error) {
	s, err := config.Load()
	if err != nil {
		return BankSyncResult{}, err
	}
	if s.GameDir == "" {
		return BankSyncResult{}, errors.New("set your EverQuest folder in Settings first")
	}
	client, err := a.officerClient()
	if err != nil {
		return BankSyncResult{}, err
	}

	build, err := a.buildBankSyncHolders(client, s.GameDir)
	if err != nil {
		return BankSyncResult{}, err
	}
	if len(build.holders) == 0 && len(build.blocked) == 0 {
		return BankSyncResult{}, errors.New("no roster character matches any inventory export in your EverQuest folder")
	}
	if len(build.holders) == 0 {
		// Every matched character is blocked on an unresolved warning —
		// return that instead of a confusing "nothing to sync" from the
		// server for an empty holders list.
		return BankSyncResult{Blocked: build.blocked}, nil
	}

	diffs, err := client.SyncBank(a.ctx, dryRun, build.holders)
	if err != nil {
		return BankSyncResult{}, err
	}
	return BankSyncResult{Diffs: diffs, Blocked: build.blocked}, nil
}

// PreviewBankSync shows what a real sync would change, without writing
// anything — same payload SubmitBankSync sends, just with dryRun=true.
func (a *App) PreviewBankSync() (BankSyncResult, error) {
	return a.runBankSync(true)
}

// SubmitBankSync actually applies the sync.
func (a *App) SubmitBankSync() (BankSyncResult, error) {
	return a.runBankSync(false)
}

// setLogPath is the only place a.logPath should be assigned once the app
// is running — it keeps a.tailer pointed at the same file, closing the
// previous one first (each Tailer holds an open file handle). Setting
// a.logPath directly would leave a stale tailer reading (or erroring
// against) the wrong path. A no-op if path is unchanged and a tailer
// already exists for it.
func (a *App) setLogPath(path string) {
	a.tailerMu.Lock()
	defer a.tailerMu.Unlock()
	if a.logPath == path && a.tailer != nil {
		return
	}
	if a.tailer != nil {
		_ = a.tailer.Close()
	}
	a.logPath = path
	if path != "" {
		limit := a.tailReadLimit
		if limit == 0 {
			limit = int64(config.DefaultLogTargetMB) * 1024 * 1024
		}
		a.tailer = logtail.New(path, limit)
	} else {
		a.tailer = nil
	}
}

// currentLogPath is the synchronized read counterpart to setLogPath — the
// active-character watcher, the announcement watcher, and the live-bid
// poller each run on their own goroutine and can race a UI-invoked
// SelectLogFile/SelectGameDir call that reassigns a.logPath concurrently.
func (a *App) currentLogPath() string {
	a.tailerMu.RLock()
	defer a.tailerMu.RUnlock()
	return a.logPath
}

// CurrentLogCharacter returns the character name the currently-watched log
// file belongs to (from its eqlog_<Character>_<server>.txt filename), or ""
// if no log is selected yet. Same helper startLiveBidPush already uses for
// "collected by" on the live-bids board — exposed here so the Attendance
// tab can prefill the Event Lead field with "probably you" instead of
// leaving it blank and only explaining the default in a tooltip
// (post-live-test-1 feedback, 2026-09-23: an officer wasn't sure where to
// set it). Still just a prefill — the officer can change or clear it, and
// the site's own default (the API key owner's current main) is unaffected.
func (a *App) CurrentLogCharacter() string {
	return eqlogs.CharacterFromPath(a.currentLogPath())
}

// readLog returns the followed log's full content so far. Backed by
// a.tailer (remediation plan Phase 2): after the first call, this only
// costs a seeked read of whatever the EQ client appended since the
// previous poll, not a full re-read of a file that can approach 1 GB.
func (a *App) readLog() (string, error) {
	a.tailerMu.RLock()
	tl := a.tailer
	a.tailerMu.RUnlock()
	if tl == nil {
		return "", errors.New("no log file selected — use Settings to pick one first")
	}
	return tl.Read()
}

// LogTailStatus backs a small diagnostics display (remediation plan Phase
// 2 task 2.5): the followed file's size, how much of it has actually been
// read, and how many times the tailer had to reset (the log was cleared
// or replaced) — visibility into whether incremental tailing is behaving,
// without adding a UI dependency on internal/logtail's own types.
type LogTailStatus struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	BytesRead  int64  `json:"bytesRead"`
	Resets     int    `json:"resets"`
	LastReadAt string `json:"lastReadAt"`
}

// GetLogTailStatus returns the current tailer's stats, or a zero-value
// LogTailStatus (not an error) when no log file is selected yet.
func (a *App) GetLogTailStatus() LogTailStatus {
	a.tailerMu.RLock()
	tl := a.tailer
	a.tailerMu.RUnlock()
	if tl == nil {
		return LogTailStatus{}
	}
	st := tl.Stat()
	out := LogTailStatus{Path: st.Path, Size: st.Size, BytesRead: st.BytesRead, Resets: st.Resets}
	if !st.LastReadAt.IsZero() {
		out.LastReadAt = st.LastReadAt.Format(time.RFC3339)
	}
	return out
}

// --- Log maintenance ("Archive & Trim") ---
//
// Ported from the sibling pq-companion desktop app's "Archive & Trim Log
// File" feature, ahead of a real incident: an officer's log grew to
// roughly 1 GB and made every Bids/Attendance capture noticeably laggy.
// See internal/logmaint for the actual algorithm and the two safety
// improvements made over pq-companion's own implementation (an atomic
// rename instead of an in-place truncate, and a re-check immediately
// before the swap).

// LogFileInfoView is a size/date snapshot of one log file, backing the
// Settings tab's log-maintenance section.
type LogFileInfoView struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	LargeFile   bool   `json:"largeFile"`
	ModifiedAt  string `json:"modifiedAt"`
	OldestEntry string `json:"oldestEntry,omitempty"`
	NewestEntry string `json:"newestEntry,omitempty"`
}

func toLogFileInfoView(info logmaint.FileInfo) LogFileInfoView {
	v := LogFileInfoView{
		Path:       info.Path,
		Size:       info.Size,
		LargeFile:  info.LargeFile,
		ModifiedAt: info.ModifiedAt.Format(time.RFC3339),
	}
	if !info.OldestEntry.IsZero() {
		v.OldestEntry = info.OldestEntry.Format(time.RFC3339)
	}
	if !info.NewestEntry.IsZero() {
		v.NewestEntry = info.NewestEntry.Format(time.RFC3339)
	}
	return v
}

// GetLogMaintenanceThresholds exposes logmaint's constants to the
// frontend rather than duplicating the numbers there — same
// never-hardcode-what-the-backend-already-knows convention this app uses
// for the site's leader-tunable EPGP settings.
type LogMaintenanceThresholds struct {
	SizeWarningBytes  int64 `json:"sizeWarningBytes"`
	KeepDays          int   `json:"keepDays"`
	LiveWriteWindowMs int64 `json:"liveWriteWindowMs"`
}

func (a *App) GetLogMaintenanceThresholds() LogMaintenanceThresholds {
	days, targetMB := config.DefaultLogRetentionDays, config.DefaultLogTargetMB
	if s, err := config.Load(); err == nil {
		days, targetMB = s.LogMaintenanceValues()
	}
	return LogMaintenanceThresholds{
		SizeWarningBytes:  int64(targetMB) * 1024 * 1024,
		KeepDays:          days,
		LiveWriteWindowMs: logmaint.LiveWriteWindow.Milliseconds(),
	}
}

// GetActiveLogInfo runs the heavier size+oldest/newest-entry scan against
// the currently-watched log — the Settings tab's "Check Log File" step.
// Errors if no log file is selected yet.
func (a *App) GetActiveLogInfo() (LogFileInfoView, error) {
	path := a.currentLogPath()
	if path == "" {
		return LogFileInfoView{}, errors.New("no log file selected — use Settings to pick one first")
	}
	thresholds := a.GetLogMaintenanceThresholds()
	info, err := logmaint.GetFileInfo(path, thresholds.SizeWarningBytes)
	if err != nil {
		return LogFileInfoView{}, err
	}
	return toLogFileInfoView(info), nil
}

// ArchiveAndTrimLog zips the given log file's ENTIRE current content to a
// verified backup next to it, then trims the live file down to the last
// logmaint.KeepDays. Refuses (mirroring pq-companion, which added this
// after a real corruption-risk bug) if the file was written to within
// logmaint.LiveWriteWindow — the EverQuest client holds its own write
// handle open on the log for the whole play session, so the officer has
// to actually camp out of the zone before this is safe to run.
//
// path is normally the currently-watched log (a.currentLogPath()), but
// any log eqlogs.Discover found under the configured game folder can be
// targeted the same way — pruning one that isn't actively being tailed
// carries none of the "release our own handle before renaming" hazard
// below, since only the actively-watched path ever has an open handle
// from this app's own tailer.
func (a *App) ArchiveAndTrimLog(path string) (ArchiveResultView, error) {
	if path == "" {
		return ArchiveResultView{}, errors.New("no log file given")
	}
	recently, modAt, err := logmaint.RecentlyWritten(path, logmaint.LiveWriteWindow)
	if err != nil {
		return ArchiveResultView{}, err
	}
	if recently {
		return ArchiveResultView{}, fmt.Errorf(
			"this log was written to at %s — camp out of EverQuest first (it still has the file open) and try again in a couple minutes",
			modAt.Format(time.Kitchen))
	}

	// Release our own tailer's handle on this exact path immediately
	// before the atomic rename — Windows refuses to rename a file over an
	// open handle that wasn't granted delete-sharing, which is exactly
	// what Go's plain os.Open (what logtail uses) does NOT grant. The
	// tailer reopens lazily on its next Read() and, since the rename
	// swaps in a different underlying file, correctly treats it as a
	// truncation/replacement and re-reads from the start of the (now
	// trimmed) file rather than concatenating stale content — the same
	// path TestTailer_Replacement already exercises, just triggered by us
	// instead of an external tool.
	beforeSwap := func() {
		if path != a.currentLogPath() {
			return
		}
		a.tailerMu.Lock()
		if a.tailer != nil {
			_ = a.tailer.Close()
		}
		a.tailerMu.Unlock()
	}

	thresholds := a.GetLogMaintenanceThresholds()
	result, err := logmaint.ArchiveAndTrim(path, thresholds.KeepDays, thresholds.SizeWarningBytes, beforeSwap)
	if err != nil {
		return ArchiveResultView{}, err
	}
	// Replace the object, rather than merely reopening it, so no large old
	// backing buffer remains reachable after a successful trim.
	a.tailerMu.Lock()
	if path == a.logPath {
		limit := a.tailReadLimit
		if limit == 0 {
			limit = int64(config.DefaultLogTargetMB) * 1024 * 1024
		}
		a.tailer = logtail.New(path, limit)
	}
	a.tailerMu.Unlock()
	return ArchiveResultView{BackupPath: result.BackupPath, OriginalBytes: result.OriginalBytes, KeptBytes: result.KeptBytes}, nil
}

// ArchiveResultView is what one Archive & Trim run produced.
type ArchiveResultView struct {
	BackupPath    string `json:"backupPath"`
	OriginalBytes int64  `json:"originalBytes"`
	KeptBytes     int64  `json:"keptBytes"`
}

// --- Attendance ---

// AttendanceResult is what the frontend's Attendance tab renders into its
// editable table — see the app's sketch (Name/Timestamp column layout).
type AttendanceResult struct {
	OccurredAt string   `json:"occurredAt"`
	Zone       string   `json:"zone"`
	Names      []string `json:"names"`
	Warnings   []string `json:"warnings"`
}

// latestPreferClosed returns the most recent snapshot, preferring one that
// closed with a "There are N players" footer — an unclosed block's name
// list is still usable but less trustworthy, so it's only chosen when
// every snapshot is unclosed. `snaps` must be non-empty.
func latestPreferClosed(snaps []parse.AttendanceSnapshot) parse.AttendanceSnapshot {
	for i := len(snaps) - 1; i >= 0; i-- {
		if !snaps[i].Unclosed {
			return snaps[i]
		}
	}
	return snaps[len(snaps)-1]
}

// CaptureAttendance re-reads the log file and returns the MOST RECENT
// "/who" or "/who guild" snapshot (both produce the same "Players on
// EverQuest:" block parse.ParseAttendance reads) — a raid night can have
// several (start/mid/end checks), and the officer only ever wants the
// latest one to record right now, same as the sketch's single "Attendance"
// capture button implies.
func (a *App) CaptureAttendance() (AttendanceResult, error) {
	raw, err := a.readLog()
	if err != nil {
		return AttendanceResult{}, err
	}

	snapshots, warnings := parse.ParseAttendance(raw)
	if len(snapshots) == 0 {
		return AttendanceResult{Warnings: warnings}, errors.New("no \"/who\" or \"/who guild\" snapshot found in the log — run one of those in-game first")
	}

	latest := latestPreferClosed(snapshots)

	// The followed log holds months of history — every `/who <name>` the
	// officer ever ran is a "block". CaptureAttendance only ever returns the
	// single latest snapshot, so a warning about some unrelated block from
	// June is pure noise. Keep only warnings for the block we're actually
	// handing back (they're all prefixed with its RFC3339 timestamp).
	sel := latest.OccurredAt.Format(time.RFC3339)
	relevant := make([]string, 0, 1)
	for _, w := range warnings {
		if strings.Contains(w, sel) {
			relevant = append(relevant, w)
		}
	}

	return AttendanceResult{
		OccurredAt: latest.OccurredAt.Format(time.RFC3339),
		Zone:       latest.Zone,
		Names:      latest.Names,
		Warnings:   relevant,
	}, nil
}

// defaultAttendanceLookbackHours bounds ListAttendanceSnapshots when the
// caller doesn't pass a window — the followed log holds months of "/who"
// blocks and the officer usually only cares about tonight's. The frontend
// lets them widen it (doing attendance the next day, a weekend quest
// timestamp) up to maxAttendanceLookbackHours.
const (
	defaultAttendanceLookbackHours = 12
	maxAttendanceLookbackHours     = 72
)

// ListAttendanceSnapshots returns every "/who" / "/who guild" block in the
// followed log from the last `lookbackHours` (0 -> default 12h, clamped to
// [1, 72]), newest first, each as its own AttendanceResult. This backs the
// Attendance tab's multi-capture workflow (post-live-test-1 LT-21/LT-22):
// an officer captures at the start, middle, and end of a raid, keeps them
// all on screen, then assigns and submits the ones they want after the
// raid instead of mid-fight. Deduped by occurredAt; per-block warnings
// attached to their block.
func (a *App) ListAttendanceSnapshots(lookbackHours int) ([]AttendanceResult, error) {
	raw, err := a.readLog()
	if err != nil {
		return nil, err
	}
	snapshots, warnings := parse.ParseAttendance(raw)
	if len(snapshots) == 0 {
		return []AttendanceResult{}, errors.New("no \"/who\" or \"/who guild\" snapshot found in the log — run one of those in-game first")
	}

	if lookbackHours <= 0 {
		lookbackHours = defaultAttendanceLookbackHours
	}
	if lookbackHours > maxAttendanceLookbackHours {
		lookbackHours = maxAttendanceLookbackHours
	}
	cutoff := time.Now().Add(-time.Duration(lookbackHours) * time.Hour)
	out := make([]AttendanceResult, 0, 8)
	seen := map[string]bool{}
	for i := len(snapshots) - 1; i >= 0; i-- {
		s := snapshots[i]
		if s.OccurredAt.Before(cutoff) {
			break
		}
		sel := s.OccurredAt.Format(time.RFC3339)
		if seen[sel] {
			continue
		}
		seen[sel] = true

		relevant := make([]string, 0)
		for _, w := range warnings {
			if strings.Contains(w, sel) {
				relevant = append(relevant, w)
			}
		}
		out = append(out, AttendanceResult{
			OccurredAt: sel,
			Zone:       s.Zone,
			Names:      s.Names,
			Warnings:   relevant,
		})
	}
	return out, nil
}

// ParseAttendanceText is CaptureAttendance for text the officer pastes in
// rather than the followed log file — the Manual Attendance form's "paste a
// chunk of logs" path (a player-run quest's attendance reaches an officer
// as a copied log snippet, not a /who the app was running for). Same
// parser, same AttendanceResult shape. Unlike CaptureAttendance it merges
// the names from EVERY "/who" block in the paste (deduped, first spelling
// kept) rather than taking only the latest — a pasted snippet may hold two
// or three checks and the officer wants everyone who was present — while
// still reporting the latest block's time and zone. Every name stays
// editable in the form before submit.
func (a *App) ParseAttendanceText(raw string) (AttendanceResult, error) {
	snapshots, warnings := parse.ParseAttendance(raw)
	if warnings == nil {
		warnings = []string{}
	}
	if len(snapshots) == 0 {
		return AttendanceResult{Warnings: warnings}, errors.New("no \"/who\" or \"/who guild\" block found in the pasted text — paste the output of a /who the officer ran in-game")
	}

	// If any block closed cleanly, merge only the closed ones — a stray
	// unclosed fragment in the paste shouldn't add phantom names. If every
	// block is unclosed, merge them all (that's all the officer has).
	anyClosed := false
	for _, s := range snapshots {
		if !s.Unclosed {
			anyClosed = true
			break
		}
	}

	seen := map[string]bool{}
	names := []string{}
	for _, s := range snapshots {
		if anyClosed && s.Unclosed {
			continue
		}
		for _, n := range s.Names {
			key := strings.ToLower(strings.TrimSpace(n))
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			names = append(names, n)
		}
	}

	latest := latestPreferClosed(snapshots)
	return AttendanceResult{
		OccurredAt: latest.OccurredAt.Format(time.RFC3339),
		Zone:       latest.Zone,
		Names:      names,
		Warnings:   warnings,
	}, nil
}

// SubmitAttendance sends exactly the names the officer is left with after
// editing/removing rows in the Attendance tab — same "submit what's on
// screen" contract as the Copy-to-clipboard button next to it, just to the
// site's ledger instead of the clipboard.
// CheckAttendanceRecorded probes whether an (activity, occurredAt) capture
// is already on the ledger, so the Attendance tab's submit-confirmation can
// flag "already recorded — this would be a no-op" before the officer
// commits (sim feedback 2026-09-09). Best-effort at the call site: a
// failure here (older site without the GET route, offline) just means no
// pre-warning, not a blocked submit.
// note is the boss name for a "New Target" capture (the site dedupes that
// bonus per boss, not per time window); empty for every other activity.
func (a *App) CheckAttendanceRecorded(activity string, occurredAt string, note string) (officerapi.AttendanceCheck, error) {
	client, err := a.officerClient()
	if err != nil {
		return officerapi.AttendanceCheck{}, err
	}
	return client.CheckAttendance(a.ctx, activity, occurredAt, note)
}

// awardEp is true by default in the UI — a rare event genuinely has no EP
// tied to it (a purely social gathering captured the normal way), and this
// keeps the attendance rows while sending points=0 for all of them. See
// officerapi.AttendanceRequest.AwardEp.
//
// eventLeadCharacterName names who Event Lead goes to when awardEventLead
// is true; empty keeps the site's default (the API key owner's own
// current main) — see officerapi.AttendanceRequest.EventLeadCharacterName.
// The attendance-taker isn't always the actual raid leader, so the
// Settings/confirm-dialog UI lets an officer name someone else instead of
// only being able to toggle their own award on/off.
//
// note is written onto every row — for a "New Target" capture, the optional
// boss name (the site dedupes that bonus on it when given).
func (a *App) SubmitAttendance(activity string, occurredAt string, names []string, zone string, raidName string, awardEp bool, awardEventLead bool, eventLeadCharacterName string, note string) (officerapi.AttendanceResponse, error) {
	client, err := a.officerClient()
	if err != nil {
		return officerapi.AttendanceResponse{}, err
	}
	return client.SubmitAttendance(a.ctx, officerapi.AttendanceRequest{
		Activity:               activity,
		OccurredAt:             occurredAt,
		CharacterNames:         names,
		Note:                   note,
		Zone:                   zone,
		RaidName:               raidName,
		AwardEp:                awardEp,
		AwardEventLead:         awardEventLead,
		EventLeadCharacterName: eventLeadCharacterName,
	})
}

// --- Bids ---

// BidRow is one candidate bid for the frontend's editable review table.
type BidRow struct {
	CharacterName string `json:"characterName"`
	OccurredAt    string `json:"occurredAt"`
	Tier          string `json:"tier"`
	Ambiguous     bool   `json:"ambiguous"`
	RawMessage    string `json:"rawMessage"`
	Superseded    bool   `json:"superseded"` // an earlier bid from the same character, kept visible but not the default winner
	// The bidder sent "cancel my bid" at or after placing this bid. The row
	// is kept and flagged, not dropped — the officer decides whether to
	// remove it (they meant it) or keep it (they re-bid, or were joking).
	CancelRequested bool `json:"cancelRequested"`
}

// BidRound is the state of one bid round the Bids tab renders. While Live
// is true the poller re-emits this on "bids:round" every few seconds as
// tells arrive; End Round & Review (EndBidRound) freezes it (Live false)
// and the officer edits/submits from there. Wrapping the rows in a struct
// rather than returning a bare []BidRow also sidesteps the Wails "extra
// return value silently dropped" gotcha for the StartedAt/Live fields.
type BidRound struct {
	ItemName string `json:"itemName"`
	// The round's immutable id (remediation plan Phase 3 task 3.1) — see
	// App.roundID. Carried by the frontend through review/park and handed
	// back to SubmitBids so the final submission names the exact round it's
	// finalizing, not just an item name that could collide with a later
	// re-drop of the same item.
	RoundID   string   `json:"roundId"`
	StartedAt string   `json:"startedAt"`
	Rows      []BidRow `json:"rows"`
	Live      bool     `json:"live"`
	// Which item id the round is for — see itemchoice.go.
	Item ItemChoice `json:"item"`
}

// newRoundID mints a random v4-shaped UUID for a bid round. Hand-rolled
// instead of a dependency — crypto/rand is the standard library, and a
// round id is purely an opaque, collision-resistant correlation key, never
// parsed or validated for RFC 4122 conformance by either side.
func newRoundID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is effectively never on a real OS — fall back
		// to something still unique enough that a round is never left
		// without an id at all.
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// splitBidCancels separates "cancel my bid" tells (a cancel word with no tier)
// from real bids, returning the bids in log order and each character's latest
// cancel time. Shared by buildRows (the officer's own table) and the live
// snapshot push, so what the officer sees as cancelled and what /live-bids
// shows can never drift apart.
func splitBidCancels(candidates []parse.BidCandidate) ([]parse.BidCandidate, map[string]time.Time) {
	bids := make([]parse.BidCandidate, 0, len(candidates))
	latestCancel := map[string]time.Time{}
	for _, c := range candidates {
		if c.Cancel && c.Tier == "" {
			k := strings.ToLower(c.CharacterName)
			if t, ok := latestCancel[k]; !ok || c.OccurredAt.After(t) {
				latestCancel[k] = c.OccurredAt
			}
			continue
		}
		bids = append(bids, c)
	}
	return bids, latestCancel
}

// cancelledBidders is the set of characters (lower-cased) whose latest cancel
// tell came at or after their newest real bid. A cancel followed by a fresh
// bid is stale — that person is bidding again.
func cancelledBidders(bids []parse.BidCandidate, latestCancel map[string]time.Time) map[string]bool {
	newestBid := map[string]time.Time{}
	for _, c := range bids {
		k := strings.ToLower(c.CharacterName)
		if t, ok := newestBid[k]; !ok || c.OccurredAt.After(t) {
			newestBid[k] = c.OccurredAt
		}
	}
	out := map[string]bool{}
	for k, ct := range latestCancel {
		if bt, ok := newestBid[k]; ok && !ct.Before(bt) {
			out[k] = true
		}
	}
	return out
}

// dropRemovedBidders filters out every tell (bids and cancels alike) from a
// bidder the officer removed mid-round, up to that bidder's cutoff.
func dropRemovedBidders(candidates []parse.BidCandidate, removed map[string]time.Time) []parse.BidCandidate {
	if len(removed) == 0 {
		return candidates
	}
	out := make([]parse.BidCandidate, 0, len(candidates))
	for _, c := range candidates {
		if cut, ok := removed[strings.ToLower(c.CharacterName)]; ok && !c.OccurredAt.After(cut) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// removedSnapshotLocked copies the live round's removal set. Caller holds
// liveBidsMu.
func (a *App) removedSnapshotLocked() map[string]time.Time {
	out := make(map[string]time.Time, len(a.roundRemoved))
	for k, v := range a.roundRemoved {
		out[k] = v
	}
	return out
}

// RemoveLiveBid takes one bidder off the round while it is still LIVE
// (before End Round): e.g. a member sent their tell to the wrong officer
// for the wrong item. Their tells so far disappear from this app's table and,
// on the poller's next tick, from the site's /live-bids board (the snapshot
// is pushed whole, so a missing bidder is removed there too). A new tell
// from them after this brings them back. roundID guards against removing
// from a round that has since been switched/ended. Returns the updated round
// so the table refreshes without waiting for the next tick.
func (a *App) RemoveLiveBid(roundID string, characterName string) (BidRound, error) {
	name := strings.TrimSpace(characterName)
	if name == "" {
		return BidRound{}, errors.New("no bidder named")
	}
	a.liveBidsMu.Lock()
	item, curID, start, choice := a.roundItem, a.roundID, a.roundStart, a.roundItemChoice
	live := a.liveBidsCancel != nil
	a.liveBidsMu.Unlock()
	if item == "" || curID != roundID || !live {
		return BidRound{}, errors.New("that round isn't live anymore — remove the bid from the review table instead")
	}
	raw, err := a.readLog()
	if err != nil {
		return BidRound{}, err
	}
	now := time.Now()
	// Cut at the bidder's newest tell in the window (exact, independent of
	// clock drift between the log and this process), or now if none found.
	cut := time.Time{}
	key := strings.ToLower(name)
	for _, c := range parse.CaptureBids(raw, start, now) {
		if strings.ToLower(c.CharacterName) == key && c.OccurredAt.After(cut) {
			cut = c.OccurredAt
		}
	}
	if cut.IsZero() {
		cut = now
	}

	a.liveBidsMu.Lock()
	if a.roundID != roundID {
		a.liveBidsMu.Unlock()
		return BidRound{}, errors.New("the round changed while removing — try again")
	}
	if a.roundRemoved == nil {
		a.roundRemoved = map[string]time.Time{}
	}
	a.roundRemoved[key] = cut
	removed := a.removedSnapshotLocked()
	a.liveBidsMu.Unlock()

	return BidRound{
		ItemName:  item,
		RoundID:   roundID,
		StartedAt: start.Format(time.RFC3339),
		Rows:      buildRows(raw, start, now, removed),
		Live:      true,
		Item:      choice,
	}, nil
}

// buildRows turns a parse window into the review-table rows the frontend
// wants: every candidate tell in log order, later-from-the-same-character
// rows flagged Superseded (kept visible, not dropped, so the officer can
// override which one wins). Shared by CaptureBids, the live poller, and
// EndBidRound so all three produce byte-identical rows for the same log.
func buildRows(raw string, startAt, stopAt time.Time, removed map[string]time.Time) []BidRow {
	candidates := dropRemovedBidders(parse.CaptureBids(raw, startAt, stopAt), removed)

	// "cancel my bid" tells don't get their own row — pull them out and use
	// them to flag the bidder's most recent bid instead.
	bidCands, latestCancel := splitBidCancels(candidates)
	cancelled := cancelledBidders(bidCands, latestCancel)

	latest := parse.ResolveLatestPerCharacter(bidCands)

	rows := make([]BidRow, 0, len(bidCands))
	for _, c := range bidCands {
		k := strings.ToLower(c.CharacterName)
		best, ok := latest[k]
		superseded := ok && !best.OccurredAt.Equal(c.OccurredAt)
		// Flag only the character's active (latest) bid, and only if the
		// cancel came at or after they placed it — a cancel before a later
		// re-bid is stale.
		cancelRequested := cancelled[k] && !superseded
		rows = append(rows, BidRow{
			CharacterName:   c.CharacterName,
			OccurredAt:      c.OccurredAt.Format(time.RFC3339),
			Tier:            c.Tier,
			Ambiguous:       c.Ambiguous,
			RawMessage:      c.RawMessage,
			Superseded:      superseded,
			CancelRequested: cancelRequested,
		})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].OccurredAt < rows[j].OccurredAt })
	return rows
}

// CaptureBids opens a live round: name the item, click once (or let the
// "send tells" watcher do it), and the round starts tracking.
//
// announcedAt is the RFC3339 timestamp of the specific "<item> send tells"
// line the watcher detected (empty when the officer clicked Capture Bids by
// hand). When set, it IS the window start — trusting the exact line the
// watcher found, rather than re-deriving with parse.FindAnnouncementStart,
// which merges announcements within a 10-min gap and so would fold a
// re-announcement back into a just-finished round. The manual path still
// uses FindAnnouncementStart. Either way the start is clamped to roundFloor
// (bumped every time a round ends) so a finished round's bids can't leak
// into the next one.
//
// From there the poller both pushes each new tell to the site's live view
// and re-emits the growing round to this app on "bids:round" until
// EndBidRound or SubmitBids. The returned BidRound is the first frame; it's
// marked Live.
func (a *App) CaptureBids(itemName string, announcedAt string) (BidRound, error) {
	if itemName == "" {
		return BidRound{}, errors.New("name the item you're collecting bids for")
	}
	raw, err := a.readLog()
	if err != nil {
		return BidRound{}, err
	}

	now := time.Now()
	var startAt time.Time
	if announcedAt != "" {
		if t, perr := time.Parse(time.RFC3339, announcedAt); perr == nil {
			startAt = t
		}
	}
	if startAt.IsZero() {
		s, ok := parse.FindAnnouncementStart(raw, itemName, now)
		if !ok {
			return BidRound{}, fmt.Errorf("no %q \"send tells\" announcement found in your log — say it in guild chat first, or check the item name spelling", itemName)
		}
		startAt = s
	}
	a.liveBidsMu.Lock()
	if !a.roundFloor.IsZero() && startAt.Before(a.roundFloor) {
		startAt = a.roundFloor
	}
	a.liveBidsMu.Unlock()

	// Switching items mid-session: clear the previous round off the site
	// unless it was already finalized (SubmitBids left it "resolved" for
	// members to review — Phase 16; the DO also sweeps this officer's
	// resolved rounds when the new item's first bid pushes).
	roundID := newRoundID()
	choice := resolveItemChoice(raw, itemName, startAt)
	a.liveBidsMu.Lock()
	prevItem, prevResolved := a.roundItem, a.roundResolved
	a.roundItem = itemName
	a.roundID = roundID
	a.roundStart = startAt
	a.roundItemChoice = choice
	a.roundResolved = false
	a.roundRemoved = nil
	a.liveBidsMu.Unlock()
	if prevItem != "" && prevItem != itemName && !prevResolved {
		a.clearLiveBids(prevItem)
	}

	// PLAN.md §15 / Phase 12 task 12.3: from here on, push each
	// newly-detected tell for this item to the site's live view, and
	// re-emit the round locally, until EndBidRound or SubmitBids stops it.
	a.startLiveBidPush(itemName, roundID, startAt)

	return BidRound{
		ItemName:  itemName,
		RoundID:   roundID,
		StartedAt: startAt.Format(time.RFC3339),
		Rows:      buildRows(raw, startAt, now, nil),
		Live:      true,
		Item:      choice,
	}, nil
}

// EndBidRound stops the live poller and returns one last, frozen scan for
// the officer to edit and submit. It does NOT clear the site's round — the
// bids stay visible on /live-bids while the officer picks a winner, and
// SubmitBids then flips that round to "resolved" (Phase 16). If the officer
// abandons the round instead, DiscardBidRound clears it, or the DO's idle
// sweep drops it after ~5 min. Idempotent-ish: with no round open it just
// returns an empty, non-live BidRound.
func (a *App) EndBidRound() (BidRound, error) {
	a.liveBidsMu.Lock()
	item, roundID, start, choice := a.roundItem, a.roundID, a.roundStart, a.roundItemChoice
	removed := a.removedSnapshotLocked()
	a.roundFloor = time.Now() // this round is done collecting — a later re-announce is a new round
	a.liveBidsMu.Unlock()

	a.stopLiveBidPush()

	if item == "" {
		return BidRound{Rows: []BidRow{}, Item: emptyItemChoice()}, nil
	}
	raw, err := a.readLog()
	if err != nil {
		return BidRound{ItemName: item, RoundID: roundID, StartedAt: start.Format(time.RFC3339), Rows: []BidRow{}, Item: choice}, err
	}
	return BidRound{
		ItemName:  item,
		RoundID:   roundID,
		StartedAt: start.Format(time.RFC3339),
		Rows:      buildRows(raw, start, time.Now(), removed),
		Live:      false,
		Item:      choice,
	}, nil
}

// DiscardBidRound throws away the current round without recording it —
// clears it off the site's live view and drops local round state. Wired to
// the Bids tab's "Discard" button.
func (a *App) DiscardBidRound() {
	a.liveBidsMu.Lock()
	item := a.roundItem
	a.roundItem = ""
	a.roundID = ""
	a.roundResolved = false
	a.roundFloor = time.Now() // don't let a re-announce re-ingest this round's bids
	a.liveBidsMu.Unlock()
	a.stopLiveBidPush()
	if item != "" {
		a.clearLiveBids(item)
	}
	a.applyPendingLogSwap()
}

// SubmitBids records every remaining row from the Bids tab as a bid (won
// or lost) and charges GP to whichever one is flagged as the winner —
// exactly one entry must have IsWinner set, which the frontend's
// "Determine Winner" (tier first, then priority) picks by default but the
// officer can override before calling this.
//
// The site rejects a same-item finalize within 12h of an existing one as a
// likely double-click (409). When confirmDuplicate is false that comes
// back as resp.Duplicate=true + resp.DuplicateMessage with a nil error, so
// the Bids tab can show "Record anyway"; calling again with
// confirmDuplicate=true records it regardless (a boss really did drop the
// same item twice in one night).
// roundID is the round's own immutable id (BidRound.RoundID, task 3.1) —
// supplied by the frontend rather than read from a.roundID because by the
// time a PARKED round is submitted, a.roundID already belongs to whatever
// round is current, not this one. Empty for a manual round or a build of
// this app that predates the field; the site treats a missing id as "no
// retry-idempotency for this submission" and falls back to its own
// item/time heuristic, same as before this task.
//
// itemID is the round's chosen copy of the item (BidRound.Item.ItemID, or
// the officer's pick) — 0 when unknown, in which case the site falls back to
// looking the name up.
func (a *App) SubmitBids(itemName string, roundID string, itemID int, entries []officerapi.BidEntry, confirmDuplicate bool, confirmPriorityOverride bool) (officerapi.BidsResponse, error) {
	client, err := a.officerClient()
	if err != nil {
		return officerapi.BidsResponse{}, err
	}
	resp, err := client.SubmitBidsChecked(a.ctx, officerapi.BidsRequest{
		ItemName:                itemName,
		ItemID:                  itemID,
		Entries:                 entries,
		ConfirmDuplicate:        confirmDuplicate,
		ConfirmPriorityOverride: confirmPriorityOverride,
		SubmissionID:            roundID,
	})
	if err == nil && !resp.Duplicate {
		a.liveBidsMu.Lock()
		a.roundItem = ""
		a.roundResolved = true
		a.roundFloor = time.Now() // finalized — a re-drop of this item is a fresh round
		a.liveBidsMu.Unlock()
		a.stopLiveBidPush()
		// Phase 16: leave the round on /live-bids, now flagged resolved, for
		// a review window rather than yanking it. The finalize route (POST
		// /api/officer/bids) no longer touches the DO at all, so this is the
		// only signal the live view gets. Send the WHOLE reviewed bid list,
		// not just the winner(s), so the dimmed card keeps showing who bid
		// what — the officer's own edits/removals in the review table are
		// exactly what members should see as the final record.
		resolveBids := make([]officerapi.ResolveLiveBidEntry, 0, len(entries))
		for _, e := range entries {
			// A cancelled bid never competed for the item — leave it off the
			// resolved card rather than show it as a losing bid.
			if e.Cancelled {
				continue
			}
			resolveBids = append(resolveBids, officerapi.ResolveLiveBidEntry{
				CharacterName: e.CharacterName,
				Tier:          e.Tier,
				OccurredAt:    e.OccurredAt,
				IsWinner:      e.IsWinner,
			})
		}
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = client.ResolveLiveBids(bg, itemName, itemID, eqlogs.CharacterFromPath(a.currentLogPath()), resolveBids)
		cancel()
		a.applyPendingLogSwap()
	}
	return resp, err
}

// SyncReviewLiveBids pushes the review table's remaining bids to the site's
// /live-bids card after the officer removes a row post-End Round. Without it
// the card kept showing a removed bid until Submit (and forever on a rot
// resolve). Best-effort: the live board is a convenience, the ledger write
// on Submit is the record.
func (a *App) SyncReviewLiveBids(itemName string, itemID int, entries []officerapi.LiveBidSnapshotEntry) error {
	if strings.TrimSpace(itemName) == "" {
		return nil
	}
	client, err := a.officerClient()
	if err != nil {
		return err
	}
	if entries == nil {
		entries = []officerapi.LiveBidSnapshotEntry{}
	}
	bg, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return client.PushLiveBidSnapshot(bg, itemName, itemID, eqlogs.CharacterFromPath(a.currentLogPath()), entries)
}

// ResolveNoBidRound closes a reviewed round with no bids as rot loot. It does
// not create a ledger row or winner: officers record any rot-loot GP charge
// separately as a linked manual entry on the site.
func (a *App) ResolveNoBidRound(itemName string, roundID string) error {
	if strings.TrimSpace(itemName) == "" {
		return errors.New("item name is required")
	}
	client, err := a.officerClient()
	if err != nil {
		return err
	}
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	capturedBy := eqlogs.CharacterFromPath(a.currentLogPath())
	// The site's /resolve only replaces the card's bids when the list is
	// non-empty, so a rot resolve after the officer removed every bid in
	// review would leave the removed bids on /live-bids. Push an empty
	// snapshot first (a snapshot always replaces wholesale), then resolve.
	_ = client.PushLiveBidSnapshot(bg, itemName, 0, capturedBy, []officerapi.LiveBidSnapshotEntry{})
	err = client.ResolveLiveBids(bg, itemName, 0, capturedBy, []officerapi.ResolveLiveBidEntry{})
	cancel()
	if err != nil {
		return err
	}
	a.liveBidsMu.Lock()
	a.roundItem = ""
	a.roundID = ""
	a.roundResolved = true
	a.roundFloor = time.Now()
	a.liveBidsMu.Unlock()
	a.stopLiveBidPush()
	a.applyPendingLogSwap()
	return nil
}

// stopLiveBidPush cancels any in-flight live-bid polling loop. Safe to
// call when none is running.
func (a *App) stopLiveBidPush() {
	a.liveBidsMu.Lock()
	defer a.liveBidsMu.Unlock()
	if a.liveBidsCancel != nil {
		a.liveBidsCancel()
		a.liveBidsCancel = nil
	}
	a.liveBidsPushStatus = nil
}

// clearLiveBids removes an item's round from the site's live view,
// best-effort with its own short-lived context (callers may be tearing down
// and have already cancelled a.ctx).
func (a *App) clearLiveBids(itemName string) {
	client, err := a.officerClient()
	if err != nil {
		return
	}
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = client.ClearLiveBids(bg, itemName)
	cancel()
}

// --- Rolls (reference-only /random tracker) ---
//
// This never touches officerapi or the site at all — confirmed with the
// leader: a roll winner is announced in-game by the officer, not recorded
// anywhere. Every method here just re-derives the current session list
// from the log fresh each call (parse.ParseRollEvents + BucketRollEvents),
// so there's no background poller to start/stop — the frontend just polls
// GetRollSessions on a plain interval while the Rolls tab is visible.

// rollStaleGap mirrors parse.staleRollGap for the Active-status check
// below (a session's own bucketing already used it to decide whether a
// later roll joins it; this second check is "is the tracked session
// itself still receiving rolls, right now").
const rollStaleGap = 5 * time.Minute

const (
	defaultRollLookbackHours = 6
	maxRollLookbackHours     = 168
)

// RollView is one roll within a RollSessionView.
type RollView struct {
	Roller     string `json:"roller"`
	Value      int    `json:"value"`
	OccurredAt string `json:"occurredAt"`
	Duplicate  bool   `json:"duplicate"`
}

// RollSessionView is one /random roll-off as shown in the Rolls tab.
type RollSessionView struct {
	ID         string     `json:"id"`
	Min        int        `json:"min"`
	Max        int        `json:"max"`
	ItemName   string     `json:"itemName"`
	StartedAt  string     `json:"startedAt"`
	LastRollAt string     `json:"lastRollAt"`
	Active     bool       `json:"active"`
	Rolls      []RollView `json:"rolls"`
	Winners    []string   `json:"winners"`
}

// rollSnapshot re-reads the log and re-buckets it under the officer's
// current boundaries/clear-floor. Pure re-derivation, no stored session
// state beyond those small maps.
func (a *App) rollSnapshot() ([]parse.RollSession, error) {
	raw, err := a.readLog()
	if err != nil {
		return nil, err
	}
	events := parse.ParseRollEvents(raw)

	a.rollsMu.Lock()
	boundaries := make(map[string]time.Time, len(a.rollBoundaries))
	for k, v := range a.rollBoundaries {
		boundaries[k] = v
	}
	clearedBefore := a.rollClearedBefore
	a.rollsMu.Unlock()

	return parse.BucketRollEvents(events, boundaries, clearedBefore), nil
}

func (a *App) rollSessionView(s parse.RollSession, now time.Time) RollSessionView {
	a.rollsMu.Lock()
	stopped := a.rollStopped[s.ID]
	label := a.rollLabels[s.ID]
	rule := a.rollWinnerRule
	a.rollsMu.Unlock()

	rolls := make([]RollView, 0, len(s.Rolls))
	for _, r := range s.Rolls {
		rolls = append(rolls, RollView{Roller: r.Roller, Value: r.Value, OccurredAt: r.OccurredAt.Format(time.RFC3339), Duplicate: r.Duplicate})
	}
	return RollSessionView{
		ID:         s.ID,
		Min:        s.Min,
		Max:        s.Max,
		ItemName:   label,
		StartedAt:  s.StartedAt.Format(time.RFC3339),
		LastRollAt: s.LastRollAt.Format(time.RFC3339),
		Active:     !stopped && now.Sub(s.LastRollAt) < rollStaleGap,
		Rolls:      rolls,
		Winners:    parse.WinnersOf(s.Rolls, rule != "lowest"),
	}
}

// GetRollSessions returns every /random roll-off currently tracked,
// newest-first. Called on a plain frontend poll — nothing here involves
// the network, so there's no latency to hide behind a push/event
// mechanism the way Bids' live-push to the site needed.
func (a *App) GetRollSessions(lookbackHours int) ([]RollSessionView, error) {
	sessions, err := a.rollSnapshot()
	if err != nil {
		return nil, err
	}

	a.rollsMu.Lock()
	removed := make(map[string]bool, len(a.rollRemoved))
	for k, v := range a.rollRemoved {
		removed[k] = v
	}
	a.rollsMu.Unlock()

	now := time.Now()
	if lookbackHours <= 0 {
		lookbackHours = defaultRollLookbackHours
	}
	if lookbackHours > maxRollLookbackHours {
		lookbackHours = maxRollLookbackHours
	}
	cutoff := now.Add(-time.Duration(lookbackHours) * time.Hour)
	out := make([]RollSessionView, 0, len(sessions))
	for i := len(sessions) - 1; i >= 0; i-- { // newest-first
		s := sessions[i]
		if s.LastRollAt.Before(cutoff) {
			continue
		}
		if removed[s.ID] {
			continue
		}
		out = append(out, a.rollSessionView(s, now))
	}
	return out, nil
}

// StopRollSession freezes one session — its rolls are final as far as
// this tracker is concerned — and forces the next /random in the same
// range to start a NEW session rather than silently reopening this one.
func (a *App) StopRollSession(id string) (RollSessionView, error) {
	sessions, err := a.rollSnapshot()
	if err != nil {
		return RollSessionView{}, err
	}
	now := time.Now()
	for _, s := range sessions {
		if s.ID != id {
			continue
		}
		a.rollsMu.Lock()
		a.rollStopped[id] = true
		a.rollBoundaries[parse.RangeKey(s.Min, s.Max)] = now
		a.rollsMu.Unlock()
		return a.rollSessionView(s, now), nil
	}
	return RollSessionView{}, fmt.Errorf("roll session not found — it may have already been cleared")
}

// RemoveRollSession hides one session from the Rolls tab entirely (a test
// /random, or a range that wasn't actually a loot roll) and, like Stop,
// forces the next roll in the same range to start fresh rather than
// silently reappearing inside the hidden session.
func (a *App) RemoveRollSession(id string) error {
	sessions, err := a.rollSnapshot()
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if s.ID != id {
			continue
		}
		a.rollsMu.Lock()
		a.rollRemoved[id] = true
		a.rollBoundaries[parse.RangeKey(s.Min, s.Max)] = time.Now()
		a.rollsMu.Unlock()
		return nil
	}
	return nil // already gone — fine
}

// SetRollItemName labels a session with a free-text item name — unlike
// Bids there's no "<item> send tells" announcement to parse the name out
// of, so the officer types it.
func (a *App) SetRollItemName(id string, itemName string) error {
	a.rollsMu.Lock()
	a.rollLabels[id] = strings.TrimSpace(itemName)
	a.rollsMu.Unlock()
	return nil
}

// GetRollWinnerRule returns the current "highest" | "lowest" preference.
func (a *App) GetRollWinnerRule() string {
	a.rollsMu.Lock()
	defer a.rollsMu.Unlock()
	return a.rollWinnerRule
}

// SetRollWinnerRule flips whether the top or bottom roll wins, applied
// live to every session (a global preference, not per-session — matches
// pq-companion). Persisted so it survives a restart.
func (a *App) SetRollWinnerRule(rule string) error {
	if rule != "highest" && rule != "lowest" {
		return fmt.Errorf("winner rule must be %q or %q", "highest", "lowest")
	}
	s, err := config.Load()
	if err != nil {
		s = config.Settings{}
	}
	s.RollWinnerRule = rule
	if err := config.Save(s); err != nil {
		return err
	}
	a.rollsMu.Lock()
	a.rollWinnerRule = rule
	a.rollsMu.Unlock()
	return nil
}

// ClearAllRolls hides every currently-tracked roll session — a fresh
// /random anywhere starts a brand-new one. Nothing is deleted from the
// log itself; this only affects what the Rolls tab shows.
func (a *App) ClearAllRolls() {
	a.rollsMu.Lock()
	a.rollClearedBefore = time.Now()
	a.rollBoundaries = map[string]time.Time{}
	a.rollStopped = map[string]bool{}
	a.rollRemoved = map[string]bool{}
	a.rollLabels = map[string]string{}
	a.rollsMu.Unlock()
}

// ServiceShutdown is Wails v3's optional teardown hook (services.go). If the
// officer quits mid-collection — before Submit resolved the round — clear it
// off the site so /live-bids doesn't show a dead round until the idle sweep.
// A round already resolved by Submit is left alone (members are reviewing
// it).
func (a *App) ServiceShutdown() error {
	a.liveBidsMu.Lock()
	item, resolved := a.roundItem, a.roundResolved
	a.liveBidsMu.Unlock()
	if item != "" && !resolved {
		a.clearLiveBids(item)
	}
	return nil
}

// buildAnnouncementMatcher returns the isItem callback DetectAnnouncement
// needs, per the officer's chosen announcement-match mode (see
// config.Settings.AnnouncementMatchMode). knownItems is called fresh on
// every check it's needed, not snapshotted once — refreshKnownItems keeps
// the site's item-name list current in the background, and a newly-looted
// item should become recognisable without restarting the watcher.
//
// itemdb mode (the default): an embedded Quarm item-name match
// (internal/items.Match, with typo tolerance for longer names) OR an exact
// match against the site's already-seen item names (parse.ExactKnownItem)
// — kept so a real ledger entry that isn't in quarm.db for some reason can
// still trigger, without reopening the door to a buff abbreviation like
// "SS/SP" the way the full structural check would (that's exactly the
// real live-test false positive this mode exists to fix). If the embedded
// index failed to load (items.Ready() == false — shouldn't happen, but
// fails safe rather than silently rejecting every candidate), this falls
// back to legacy mode automatically.
//
// legacy mode: parse.IsPlausibleItem — the original Capitalized-words
// structural check, kept as a Settings fallback (internal/items.md in
// CLAUDE.md has the tradeoff).
func buildAnnouncementMatcher(mode string, knownItems func() []string) func(string) bool {
	legacy := func(name string) bool { return parse.IsPlausibleItem(name, knownItems()) }
	if mode == config.AnnouncementMatchLegacy {
		return legacy
	}
	return func(name string) bool {
		if !items.Ready() {
			return legacy(name)
		}
		if _, ok := items.Match(name); ok {
			return true
		}
		return parse.ExactKnownItem(name, knownItems())
	}
}

// startAnnouncementWatch (re)starts the background goroutine that polls the
// selected log for the officer's own "<item> send tells" line and emits
// "bids:announcement" for the frontend to auto-start a round. No-op if no
// log file is selected or the AutoDetectBids setting is off. Only ever
// looks at *new* lines (after the moment it starts), so a "send tells" the
// officer said before opening the app doesn't fire.
func (a *App) startAnnouncementWatch() {
	a.stopAnnouncementWatch()
	if a.currentLogPath() == "" {
		return
	}
	matchMode := config.AnnouncementMatchItemDB
	if s, err := config.Load(); err == nil {
		if !s.AutoDetectBidsEnabled() {
			return
		}
		matchMode = s.AnnouncementMatchMode()
	}
	isItem := buildAnnouncementMatcher(matchMode, a.snapshotKnownItems)

	ctx, cancel := context.WithCancel(a.ctx)
	a.annMu.Lock()
	a.annCancel = cancel
	a.annLastSeen = time.Now()
	a.annMu.Unlock()

	go func() {
		// Prime the item-name cache once up front, then keep it fresh so a
		// newly-looted item becomes recognisable within a few minutes.
		go a.refreshKnownItems()

		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		const refreshEveryNTicks = 45 // ~3 min
		tick := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if tick++; tick%refreshEveryNTicks == 0 {
				go a.refreshKnownItems()
			}

			raw, err := a.readLog()
			if err != nil {
				continue
			}

			a.annMu.Lock()
			since := a.annLastSeen
			a.annMu.Unlock()

			item, at, ok := parse.DetectAnnouncement(raw, since, time.Now(), isItem)
			if !ok {
				continue
			}

			a.annMu.Lock()
			// Guard against a slow tick racing a stop/restart.
			if a.annCancel == nil {
				a.annMu.Unlock()
				return
			}
			a.annLastSeen = at
			a.annMu.Unlock()

			// A "<same item> send tells - last call" reminder while that
			// round is still open is NOT a new round — officers ping the
			// item two or three times over a 5-8 minute collection, and
			// "last call" often lands well after the opening call. As long
			// as roundItem is still set (the officer hasn't clicked End
			// Round / Submit / Clear), any same-item announcement is part of
			// the same round — swallow it, no time limit. annLastSeen was
			// advanced above so it won't re-fire. Once the round is closed
			// roundItem is "" and a fresh drop of the same item comes
			// through normally; a *different* item mid-round still raises the
			// Switch banner.
			a.liveBidsMu.Lock()
			current := a.roundItem
			a.liveBidsMu.Unlock()
			if isSameRoundItem(current, item) {
				continue
			}

			a.app.Event.Emit("bids:announcement", announcementEvent{
				ItemName:    item,
				AnnouncedAt: at.Format(time.RFC3339),
			})
		}
	}()
}

// isSameRoundItem reports whether a freshly-detected announcement is for
// the round that's already open. Exact match, or one name is a prefix of
// the other after normalising — so "<item> send tells last call" that
// `extractItemName` didn't fully clean still counts as the same round, not
// a new one. Empty `current` (no open round) is never a match.
func isSameRoundItem(current, detected string) bool {
	norm := func(s string) string {
		return strings.ToLower(strings.Join(strings.Fields(s), " "))
	}
	c, d := norm(current), norm(detected)
	if c == "" || d == "" {
		return false
	}
	return c == d || strings.HasPrefix(d, c+" ") || strings.HasPrefix(c, d+" ")
}

// stopAnnouncementWatch cancels the announcement watcher. Safe to call when
// none is running.
func (a *App) stopAnnouncementWatch() {
	a.annMu.Lock()
	defer a.annMu.Unlock()
	if a.annCancel != nil {
		a.annCancel()
		a.annCancel = nil
	}
}

// activeLogEvent is emitted on "log:active" whenever the followed character
// changes, so the Settings screen and the sidebar footer can update
// without polling.
type activeLogEvent struct {
	Path      string `json:"path"`
	Character string `json:"character"`
	Server    string `json:"server"`
}

// startActiveLogWatch (re)starts the goroutine that follows the officer's
// active character: every 10s it re-checks which eqlog under GameDir is
// being written to and, if that's changed, re-points logPath and the
// announcement watch at it. No-op unless a GameDir is configured and the
// officer hasn't overridden it with a hand-picked file (ManualLogPath).
//
// A swap is DEFERRED while a bid round is live — rewinding the capture
// window onto a different file mid-round would drop the round's bids. The
// pending path is stashed and applied by applyPendingLogSwap when the
// round closes.
func (a *App) startActiveLogWatch() {
	a.stopActiveLogWatch()

	s, err := config.Load()
	if err != nil || s.GameDir == "" || s.ManualLogPath {
		return
	}

	ctx, cancel := context.WithCancel(a.ctx)
	a.activeLogMu.Lock()
	a.activeLogCancel = cancel
	a.activeLogMu.Unlock()

	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}

			active, ok := a.resolveActiveLog(s.GameDir)
			if !ok || active.Path == a.currentLogPath() {
				continue
			}

			a.liveBidsMu.Lock()
			roundLive := a.roundItem != ""
			if roundLive {
				a.pendingLogPath = active.Path
			}
			a.liveBidsMu.Unlock()
			if roundLive {
				continue // apply once the round closes
			}

			a.switchActiveLog(active)
		}
	}()
}

// switchActiveLog re-points logPath at a newly-active character's log,
// persists it, restarts the announcement watch against it, and tells the
// frontend.
func (a *App) switchActiveLog(active eqlogs.CharacterLog) {
	a.setLogPath(active.Path)
	a.persistLogPath(active.Path)
	a.startAnnouncementWatch()
	if a.app != nil {
		a.app.Event.Emit("log:active", activeLogEvent{
			Path:      active.Path,
			Character: active.Character,
			Server:    active.Server,
		})
	}
}

// applyPendingLogSwap performs a character-swap the watcher deferred
// because a round was live. Called from the round-closing paths
// (EndBidRound, SubmitBids). Under liveBidsMu already? No — callers must
// NOT hold it (switchActiveLog does its own work); they call this after
// clearing roundItem and releasing the lock.
func (a *App) applyPendingLogSwap() {
	a.liveBidsMu.Lock()
	path := a.pendingLogPath
	a.pendingLogPath = ""
	a.liveBidsMu.Unlock()
	if path == "" || path == a.currentLogPath() {
		return
	}
	s, err := config.Load()
	if err != nil || s.GameDir == "" {
		return
	}
	for _, l := range mustDiscover(s.GameDir) {
		if l.Path == path {
			a.switchActiveLog(l)
			return
		}
	}
}

// mustDiscover is eqlogs.Discover with the error swallowed to an empty
// slice — used where a scan failure just means "no swap this time".
func mustDiscover(gameDir string) []eqlogs.CharacterLog {
	logs, err := eqlogs.Discover(gameDir)
	if err != nil {
		return nil
	}
	return logs
}

// stopActiveLogWatch cancels the active-character watcher. Safe to call
// when none is running.
func (a *App) stopActiveLogWatch() {
	a.activeLogMu.Lock()
	defer a.activeLogMu.Unlock()
	if a.activeLogCancel != nil {
		a.activeLogCancel()
		a.activeLogCancel = nil
	}
}

// startLiveBidPush polls the log every few seconds for bid tells newly
// detected since the last poll (within the same [startAt, now) window
// CaptureBids itself scans) and pushes each one to the site's live-bids
// endpoint — PLAN.md §15 / Phase 12 task 12.3, giving the website's live
// view visibility into bids as they come in, before the officer finalizes.
// Cancels any previous poller first: naming a new item and clicking
// Capture Bids again implies the previous round is over, same reasoning
// the DO's own /push handler uses to start a fresh round server-side.
//
// Normally parse.CaptureBids is append-only across ticks for a fixed
// startAt against a growing log — each scan reproduces the previous tick's
// candidates as an exact prefix plus new ones at the end — so a count is
// enough to push just the new tail. If that invariant breaks (the log was
// truncated and rewritten under a live round — e.g. a fresh cmd/simlog run
// — so the scan is no longer a superset of what we pushed) the poller
// re-pushes from scratch; the DO de-dupes by character so that's safe.
//
// Best-effort throughout: a push failure (offline, key rejected) is
// silently skipped, same as the app's other best-effort background calls
// (FetchKnownItems, the startup settings fetch) — CaptureBids/SubmitBids
// stay the real record regardless of whether this side channel works.
// pushCursor is how many of the current scan's candidates the poller has
// already pushed, given the previous tick's count and the OccurredAt of the
// last candidate it pushed. Normally that's just prevPushed (append-only
// growth). It returns 0 when the scan is no longer an append-only superset
// of what we pushed — fewer candidates than we'd pushed, or a different
// candidate now sitting where the last-pushed one was — which means the log
// was truncated and rewritten under a live round (a fresh cmd/simlog run,
// say); re-pushing from scratch is safe since the DO de-dupes by character.
func pushCursor(candidates []parse.BidCandidate, prevPushed int, prevLastAt time.Time) int {
	if prevPushed > 0 && (len(candidates) < prevPushed || !candidates[prevPushed-1].OccurredAt.Equal(prevLastAt)) {
		return 0
	}
	return prevPushed
}

// LiveBidPushStatus backs a small "is this actually reaching the site"
// indicator (remediation plan Phase 2 task 2.5) — the officer's own
// "bids:round" view updates from the local log regardless, so without
// this they'd have no way to notice the site delivery side is stuck
// until a member says the live board looks wrong.
type LiveBidPushStatus struct {
	LastDeliveredAt string `json:"lastDeliveredAt"`
	PendingRetry    bool   `json:"pendingRetry"`
	LastError       string `json:"lastError"`
}

// GetLiveBidPushStatus returns the current round's delivery status, or a
// zero value when no round is live.
func (a *App) GetLiveBidPushStatus() LiveBidPushStatus {
	a.liveBidsMu.Lock()
	status := a.liveBidsPushStatus
	a.liveBidsMu.Unlock()
	if status == nil {
		return LiveBidPushStatus{}
	}
	return status.snapshot()
}

// startLiveBidPush runs two independent loops for the round's lifetime,
// both stopped by the same ctx (stopLiveBidPush / a round ending):
//
//   - the ingestion loop below, which reads the log, re-emits "bids:round"
//     to the officer's own UI, and hands the latest snapshot to a mailbox;
//   - runLivePushDelivery (livebidpush.go), which drains that mailbox and
//     does the actual HTTP push, on its own schedule.
//
// Splitting them (remediation plan Phase 2 task 2.4) means a slow or
// stalled site connection can never delay the officer's own live view of
// their round — before this, both were one sequential loop, so a hung
// push held up the very next log read too.
func (a *App) startLiveBidPush(itemName string, roundID string, startAt time.Time) {
	a.stopLiveBidPush()

	ctx, cancel := context.WithCancel(a.ctx)
	mailbox := newLivePushMailbox()
	status := &livePushStatus{}
	a.liveBidsMu.Lock()
	a.liveBidsCancel = cancel
	a.liveBidsPushStatus = status
	a.liveBidsMu.Unlock()

	// Which of the officer's characters is capturing this round — the site
	// shows it as "collected by" (LT-07). Fixed for the round's lifetime: a
	// character swap is deferred while a round is live (startActiveLogWatch).
	capturedBy := eqlogs.CharacterFromPath(a.currentLogPath())

	if client, err := a.officerClient(); err == nil {
		go runLivePushDelivery(ctx, mailbox, status, client)
	}

	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		// Signature of the last snapshot enqueued. Seeded to a value no
		// real scan produces so the very first tick enqueues — an empty
		// snapshot puts the round on the site's board ("no bids yet") the
		// moment the announcement lands, instead of only once the first
		// tell arrives.
		lastSig := "\x00"
		idleTicks := 0
		// The DO's live TTL is 90s, so a heartbeat every ~20s on a quiet
		// round is plenty of margin — and keeps per-key request volume low
		// when 1-10 officers are all polling at once during a raid
		// (PLAN.md §15). A changed snapshot still enqueues immediately.
		const heartbeatEveryNIdleTicks = 4
		// Even an unchanged snapshot is re-sent every ~60s so the board
		// self-heals if the site's DO lost the round (eviction, a dropped
		// push) — the snapshot is idempotent, so this costs nothing but a
		// small request.
		const resendEveryNIdleTicks = 12

		for {
			select {
			case <-ctx.Done():
				// Just stop polling. Whether the site's round is cleared,
				// resolved, or left to idle-sweep is decided by whichever
				// call stopped this poller — EndBidRound leaves it,
				// SubmitBids resolves it, DiscardBidRound / a round switch /
				// ServiceShutdown clear it.
				return
			case <-ticker.C:
			}

			raw, err := a.readLog()
			if err != nil {
				continue
			}
			now := time.Now()
			a.liveBidsMu.Lock()
			var removed map[string]time.Time
			if a.roundID == roundID {
				removed = a.removedSnapshotLocked()
			}
			a.liveBidsMu.Unlock()
			// Bidders the officer removed mid-round are gone from both the
			// local table and the site snapshot below.
			candidates := dropRemovedBidders(parse.CaptureBids(raw, startAt, now), removed)

			// Re-emit the round to THIS app every tick (bids or not) so the
			// Bids tab's live table and bid count track reality without its
			// own timer. Local-only and entirely independent of the mailbox
			// below — the officer's own view updates even with no API key
			// set, or while a push is stuck retrying.
			// The item choice is read fresh each tick so an officer's pick
			// from the variant picker (SetBidRoundItem) reaches both the
			// local view and the site's board on the next tick.
			a.liveBidsMu.Lock()
			choice := a.roundItemChoice
			if a.roundID != roundID {
				choice = emptyItemChoice()
			}
			a.liveBidsMu.Unlock()

			a.app.Event.Emit("bids:round", BidRound{
				ItemName:  itemName,
				RoundID:   roundID,
				StartedAt: startAt.Format(time.RFC3339),
				Rows:      buildRows(raw, startAt, now, removed),
				Live:      true,
				Item:      choice,
			})

			// The site's snapshot: every tell in log order (the board keeps
			// the latest per character, same as the review table). A
			// "cancel my bid" tell has no tier and never shows as a bid —
			// and it takes the bidder's own bid off the board with it: the
			// site replaces the round wholesale from this list, so a
			// cancelled bidder simply has to be missing (they used to stay
			// on /live-bids because only the cancel tell itself was
			// skipped). A re-bid after the cancel brings them back.
			bidCands, latestCancel := splitBidCancels(candidates)
			cancelled := cancelledBidders(bidCands, latestCancel)
			snapshot := make([]officerapi.LiveBidSnapshotEntry, 0, len(bidCands))
			var sb strings.Builder
			fmt.Fprintf(&sb, "item:%d\n", choice.ItemID)
			for _, c := range bidCands {
				if cancelled[strings.ToLower(c.CharacterName)] {
					continue
				}
				at := c.OccurredAt.Format(time.RFC3339)
				snapshot = append(snapshot, officerapi.LiveBidSnapshotEntry{CharacterName: c.CharacterName, Tier: c.Tier, OccurredAt: at})
				sb.WriteString(c.CharacterName)
				sb.WriteByte('|')
				sb.WriteString(c.Tier)
				sb.WriteByte('|')
				sb.WriteString(at)
				sb.WriteByte('\n')
			}
			sig := sb.String()

			if sig == lastSig {
				idleTicks++
				if idleTicks%resendEveryNIdleTicks == 0 {
					mailbox.Put(livePushJob{itemName: itemName, itemID: choice.ItemID, capturedBy: capturedBy, entries: snapshot, sig: sig})
				} else if idleTicks%heartbeatEveryNIdleTicks == 1 {
					mailbox.Put(livePushJob{itemName: itemName, sig: sig}) // entries == nil => heartbeat-only
				}
				continue
			}
			idleTicks = 0
			lastSig = sig
			mailbox.Put(livePushJob{itemName: itemName, itemID: choice.ItemID, capturedBy: capturedBy, entries: snapshot, sig: sig})
		}
	}()
}

// BidSwitchResult is what SwitchBidRound hands the Bids tab: the round
// that was open, frozen and cut at the new announcement (Parked — for the
// officer to review and submit after), and the new live round (Current).
type BidSwitchResult struct {
	Parked  BidRound `json:"parked"`
	Current BidRound `json:"current"`
}

// SwitchBidRound (2026-09-10): a second "<item> send tells" landed while a
// round was still live. The old flow made the officer click "Switch",
// which DISCARDED the first round's bids and, until clicked, left the
// second item's early tells unassigned. Now the Bids tab calls this the
// moment the watcher fires: the open round is frozen with every tell up
// to the new announcement, and the new item goes live from its
// announcement time, so nothing said in between is lost. Tells after the
// announcement belong to the new item — the guild's own convention; the
// occasional straggler for the old item is what the review table's
// "+ Add bid manually" is for. The parked round stays on the site's
// board as-is (it's still a real, unfinished round); Submit later flips it
// to resolved exactly as before.
func (a *App) SwitchBidRound(nextItem string, announcedAt string) (BidSwitchResult, error) {
	nextItem = strings.TrimSpace(nextItem)
	if nextItem == "" {
		return BidSwitchResult{}, errors.New("name the item you're switching to")
	}
	at := time.Now()
	if t, err := time.Parse(time.RFC3339, announcedAt); err == nil && !t.IsZero() {
		at = t
	}

	a.liveBidsMu.Lock()
	item, roundID, start, prevChoice := a.roundItem, a.roundID, a.roundStart, a.roundItemChoice
	prevRemoved := a.removedSnapshotLocked()
	a.liveBidsMu.Unlock()
	a.stopLiveBidPush()

	raw, err := a.readLog()
	if err != nil {
		return BidSwitchResult{}, err
	}
	if item == "" {
		prevChoice = emptyItemChoice()
	}
	parked := BidRound{ItemName: item, RoundID: roundID, StartedAt: start.Format(time.RFC3339), Rows: []BidRow{}, Item: prevChoice}
	if item != "" {
		if at.Before(start) {
			at = start
		}
		parked.Rows = buildRows(raw, start, at, prevRemoved)
	}

	// A genuinely new round gets its own id — the parked round keeps the
	// one it already had (task 3.1: immutable for the life of a round), so
	// the officer's eventual SubmitBids for either one names the exact
	// round, not whichever happened to be "current" in Go's state at that
	// moment (which by then is neither — see SubmitBids's roundID param).
	nextRoundID := newRoundID()
	nextChoice := resolveItemChoice(raw, nextItem, at)

	// The parked round is done collecting: the floor moves to the new
	// announcement — NOT to "now" as EndBidRound does — so the new round
	// legitimately starts at `at` and picks up every tell sent since.
	a.liveBidsMu.Lock()
	a.roundFloor = at
	a.roundItem = nextItem
	a.roundID = nextRoundID
	a.roundStart = at
	a.roundItemChoice = nextChoice
	a.roundResolved = false
	a.roundRemoved = nil
	a.liveBidsMu.Unlock()

	a.startLiveBidPush(nextItem, nextRoundID, at)
	return BidSwitchResult{
		Parked: parked,
		Current: BidRound{
			ItemName:  nextItem,
			RoundID:   nextRoundID,
			StartedAt: at.Format(time.RFC3339),
			Rows:      buildRows(raw, at, time.Now(), nil),
			Live:      true,
			Item:      nextChoice,
		},
	}, nil
}
