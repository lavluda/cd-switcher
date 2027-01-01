// Package clicreds lets each CD-Switcher account remember its own Claude Code
// (CLI) login. Claude Code keeps its OAuth login in one macOS Keychain item
// (on Linux and Windows, in ~/.claude/.credentials.json) and the matching
// profile under "oauthAccount" in ~/.claude.json. Save copies the
// account's part of both into an item of our own; Restore puts an account's
// copy back, so the CLI follows the account that is switched to.
//
// Only the account keys move. Everything else in the live item (MCP OAuth
// grants, plugin secrets) belongs to this machine and stays put. Writes happen
// under Claude Code's own locks so a token refresh can never interleave, and a
// small journal lets the next launch finish a switch that was cut off.
//
// The live login is not always the active account's: adding an account leaves
// it alone, a switch can fail, and the user can sign in by hand. So its owner
// is recorded, and checked against the live profile before anything is saved.
package clicreds

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lavluda/cd-switcher/internal/cfgfile"
	"github.com/lavluda/cd-switcher/internal/fslock"
)

const liveService = "Claude Code-credentials"

// accountKeys follow the account; the same set Claude Code's /login clears.
var accountKeys = []string{
	"claudeAiOauth",
	"organizationUuid",
	"trustedDeviceToken",
	"enterpriseGateway",
	"designOauth",
	"trustedDeviceEnrolledAfterRefusalAtMs",
	"cloudSessionsOauth",
}

// cacheKeys in ~/.claude.json describe the signed-in account; Claude Code
// clears the same set on logout and fetches them again.
var cacheKeys = []string{
	"additionalModelOptionsCache",
	"additionalModelOptionsAnsweredAt",
	"additionalModelCostsCache",
	"modelAccessCache",
	"orgModelDefaultCache",
	"cachedArtifactRoster",
	"artifactRosterDenied",
	"lastSeenOrgDefaultUpdatedAt",
	"clientDataCache",
	"clientDataCacheSlots",
	"autoCompactWindowsCache",
	"cachedUsageUtilization",
	"metricsStatusCache",
	"metricsStatusCacheByPrincipal",
	"githubWebConnectionStatusCache",
	"unusedLimitResetStatusCache",
	"startupPrefetchedAt",
	"cachedExtraUsageDisabledReason",
	"penguinModeOrgEnabled",
}

// profileKey carries the account's ~/.claude.json "oauthAccount" inside our
// own stored item, next to its credential keys.
const profileKey = "cdswitcherOauthAccount"

const (
	journalName = "cli-switch.journal"
	// ownerName holds the ID of the account whose login is live. An empty file
	// means that is unknown; a missing one, that it was never recorded.
	ownerName = "cli-owner"
)

// home is swapped in tests.
var home = os.UserHomeDir

func storedService(id string) string { return "CD-Switcher CLI " + id }

// Save copies the live CLI login's account keys, plus its profile, into the
// item of the account it belongs to, which need not be active, the account in
// use now. When the owner cannot be told, nothing is saved and it is an error.
// A CLI that was signed out while its owner was active clears that item, so
// the account later restores as signed out rather than as a stale login.
func Save(stateDir, active string, ids []string) error {
	return saveLive(stateDir, active, ids, unfinished(stateDir))
}

// unfinished reports whether a Restore was cut off or failed, so that a login
// without a profile may be either account's.
func unfinished(stateDir string) bool {
	_, err := os.Stat(filepath.Join(stateDir, journalName))
	return !errors.Is(err, fs.ErrNotExist)
}

func saveLive(stateDir, active string, ids []string, unfinished bool) error {
	err := save(stateDir, active, ids, unfinished)
	if err != nil {
		// The active account may change before the next try, so a login that
		// was not identified now must not be guessed at then.
		err = errors.Join(err, setOwner(stateDir, ""))
	}
	return err
}

func save(stateDir, active string, ids []string, unfinished bool) error {
	h, err := home()
	if err != nil {
		return err
	}
	blob, found, err := read(liveService, keychainAccount())
	if err != nil {
		return err
	}
	acct := map[string]json.RawMessage{}
	if found {
		live, err := parseObject(blob)
		if err != nil {
			return fmt.Errorf("live Claude Code login: %w", err)
		}
		acct = pick(live, accountKeys)
	}
	doc, err := readJSONFile(globalConfig(h))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: %w", globalConfig(h), err)
	}
	prof := doc["oauthAccount"]
	owner, recorded, err := readOwner(stateDir)
	if err != nil {
		return err
	}

	if len(acct) == 0 {
		if prof == nil && !unfinished && owner != "" && owner == active {
			return remove(storedService(owner), "")
		}
		return nil
	}

	copies := map[string]map[string]json.RawMessage{}
	for _, id := range ids {
		blob, found, err := read(storedService(id), "")
		if err != nil {
			return err
		}
		if found {
			copies[id], _ = parseObject(blob) // a damaged copy matches nothing
		}
	}
	has := func(id string) bool { _, ok := copies[id]; return ok }
	put := func(id string) error {
		if prof != nil {
			acct[profileKey] = prof
		}
		out, err := json.Marshal(acct)
		if err != nil {
			return err
		}
		if err := write(storedService(id), keychainAccount(), string(out)); err != nil {
			return err
		}
		return setOwner(stateDir, id)
	}

	// Two accounts can hold the same login; the likelier owner comes first.
	order := append([]string{owner, active}, ids...)
	for _, id := range order {
		token := copies[id]["claudeAiOauth"]
		if token == nil || !bytes.Equal(token, acct["claudeAiOauth"]) {
			continue
		}
		if sameAccount(prof, copies[id][profileKey]) {
			return put(id)
		}
		// Already saved, and with a profile that the live one must not replace:
		// older versions could be cut off with the two out of step.
		return setOwner(stateDir, id)
	}
	for _, id := range order {
		if sameAccount(prof, copies[id][profileKey]) {
			return put(id)
		}
	}
	switch {
	case prof == nil && !unfinished && slices.Contains(ids, owner):
		return put(owner) // nothing contradicts the record
	case !slices.Contains(ids, active) || has(active):
		// A saved login is never replaced by one that is not known to be its own.
	case !recorded && len(copies) == 0:
		return put(active) // the first login ever saved
	case prof != nil && owner == active,
		prof != nil && copies[owner][profileKey] != nil:
		return put(active) // its first sign-in, made by hand
	}
	var who struct {
		Email string `json:"emailAddress"`
	}
	_ = json.Unmarshal(prof, &who)
	if who.Email == "" {
		who.Email = "an unknown account"
	}
	return fmt.Errorf("it is signed in to %s, which matches no login saved here, so it was left as it is. Run /logout in Claude Code, then switch accounts again", who.Email)
}

// sameAccount compares two "oauthAccount" profiles. One person can be signed
// in to several organizations, each with a login of its own.
func sameAccount(a, b json.RawMessage) bool {
	type ident struct {
		Account string `json:"accountUuid"`
		Org     string `json:"organizationUuid"`
		Email   string `json:"emailAddress"`
	}
	var x, y ident
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	if x.Org != "" && y.Org != "" && x.Org != y.Org {
		return false
	}
	if x.Account != "" && y.Account != "" {
		return x.Account == y.Account
	}
	return x.Email != "" && strings.EqualFold(x.Email, y.Email)
}

func readOwner(stateDir string) (id string, recorded bool, err error) {
	b, err := os.ReadFile(filepath.Join(stateDir, ownerName))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return strings.TrimSpace(string(b)), err == nil, err
}

func setOwner(stateDir, id string) error {
	return cfgfile.WriteFile(filepath.Join(stateDir, ownerName), []byte(id), true)
}

// Restore saves the live CLI login as Save does, then makes id's saved login
// the live one and reports whether it had one. An account with none leaves the
// CLI signed out, so it never inherits the previous account's login. from is
// the account that was active until now. stateDir holds the journal.
func Restore(stateDir, from, id string, ids []string) (bool, error) {
	h, err := home()
	if err != nil {
		return false, err
	}
	cutOff := unfinished(stateDir)
	// Until this is removed, Recover tries again on the next launch.
	journal := filepath.Join(stateDir, journalName)
	if err := cfgfile.WriteFile(journal, []byte(id), true); err != nil {
		return false, err
	}
	// Claude Code's refresh locks keep it from rotating the token between the
	// save and the swap. Both are held until the profile is written too.
	dir := filepath.Join(h, ".claude")
	refreshA, err := fslock.Acquire(filepath.Join(dir, ".oauth_refresh.lock"), 60*time.Second, 10*time.Second)
	if err != nil {
		return false, err
	}
	defer refreshA.Release()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		real = dir
	}
	refreshB, err := fslock.Acquire(real+".lock", 60*time.Second, 10*time.Second)
	if err != nil {
		return false, err
	}
	defer refreshB.Release()

	if err := saveLive(stateDir, from, ids, cutOff); err != nil {
		return false, err
	}
	found, err := commit(h, id)
	if err != nil {
		return false, err
	}
	if err := setOwner(stateDir, id); err != nil {
		return false, err
	}
	return found, os.Remove(journal)
}

// Recover finishes a Restore that was interrupted, for instance by a crash
// between the Keychain write and the ~/.claude.json write. One for an account
// that is no longer active is left alone.
func Recover(stateDir, active string, ids []string) error {
	b, err := os.ReadFile(filepath.Join(stateDir, journalName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// An empty journal was cut off while being written. That is only done once
	// Claude Desktop has switched, so it was for the active account.
	id := strings.TrimSpace(string(b))
	if active == "" || id != "" && id != active {
		return nil
	}
	_, err = Restore(stateDir, active, active, ids)
	return err
}

// Forget deletes the account's saved CLI login, and what is recorded about it:
// a later account can get the same ID.
func Forget(stateDir, id string) error {
	owner, recorded, err := readOwner(stateDir)
	if err != nil {
		return err
	}
	_, saved, err := read(storedService(id), "")
	if err != nil {
		return err
	}
	journal := filepath.Join(stateDir, journalName)
	b, _ := os.ReadFile(journal)
	restoring := strings.TrimSpace(string(b)) == id
	if owner == id || restoring || saved && !recorded {
		if err := setOwner(stateDir, ""); err != nil {
			return err
		}
	}
	if restoring {
		if err := os.Remove(journal); err != nil {
			return err
		}
	}
	return remove(storedService(id), "")
}

// commit swaps the live login for id's saved one. The profile is taken out
// first and put in last, so that one found beside a login is always its own.
func commit(h, id string) (bool, error) {
	blob, found, err := read(storedService(id), "")
	if err != nil {
		return false, err
	}
	stored := map[string]json.RawMessage{}
	if found {
		if stored, err = parseObject(blob); err != nil {
			return false, fmt.Errorf("saved CLI login: %w", err)
		}
	}
	before, _, err := read(liveService, keychainAccount())
	if err != nil {
		return false, err
	}
	path := globalConfig(h)
	doc, _ := readJSONFile(path)
	if err := writeProfile(path, nil); err != nil {
		return false, err
	}
	if err := writeLive(filepath.Join(h, ".claude"), stored); err != nil {
		if now, _, rerr := read(liveService, keychainAccount()); rerr == nil && now == before {
			err = errors.Join(err, writeProfile(path, doc["oauthAccount"]))
		}
		return false, err
	}
	return found, writeProfile(path, stored[profileKey])
}

// writeLive replaces the live item's account keys with the stored ones and
// keeps every other key, under Claude Code's storage lock.
func writeLive(dir string, stored map[string]json.RawMessage) error {
	lock, err := fslock.Acquire(filepath.Join(dir, ".storage-write.lock"), 15*time.Second, 10*time.Second)
	if err != nil {
		return err
	}
	defer lock.Release()

	acct := keychainAccount()
	blob, found, err := read(liveService, acct)
	if err != nil {
		return err
	}
	live := map[string]json.RawMessage{}
	if found {
		if live, err = parseObject(blob); err != nil {
			return fmt.Errorf("live Claude Code login: %w", err)
		}
	}
	merged := merge(live, stored)
	if len(merged) == 0 {
		return remove(liveService, acct)
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return err
	}
	return write(liveService, acct, string(out))
}

// merge is live without its account keys, plus stored's account keys.
func merge(live, stored map[string]json.RawMessage) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for k, v := range live {
		out[k] = v
	}
	for _, k := range accountKeys {
		delete(out, k)
		if v, ok := stored[k]; ok {
			out[k] = v
		}
	}
	return out
}

func pick(m map[string]json.RawMessage, keys []string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

// writeProfile sets (or, for nil, removes) "oauthAccount" in ~/.claude.json
// and drops the account caches, under Claude Code's config lock. Every other
// key is kept. A file that is not a JSON object is left alone.
func writeProfile(path string, account json.RawMessage) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real // keep a dotfiles symlink pointing at the real file
	}
	lock, err := fslock.Acquire(path+".lock", 10*time.Second, 8*time.Second)
	if err != nil {
		return err
	}
	defer lock.Release()

	doc, err := readJSONFile(path)
	mode := fs.FileMode(0o600)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		doc = map[string]json.RawMessage{}
	case err != nil:
		return fmt.Errorf("%s: %w; left unchanged", path, err)
	default:
		if fi, err := os.Stat(path); err == nil {
			mode = fi.Mode().Perm()
		}
	}
	if account != nil {
		doc["oauthAccount"] = account
	} else {
		delete(doc, "oauthAccount")
	}
	for _, k := range cacheKeys {
		delete(doc, k)
	}
	if _, ok := doc["hasCompletedOnboarding"]; !ok {
		doc["hasCompletedOnboarding"] = json.RawMessage("true")
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".cdswitcher-tmp"
	if err := os.WriteFile(tmp, out, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// globalConfig is Claude Code's ~/.claude.json, or the legacy
// ~/.claude/.config.json when that one exists and is not empty.
func globalConfig(h string) string {
	legacy := filepath.Join(h, ".claude", ".config.json")
	if fi, err := os.Stat(legacy); err == nil && fi.Size() > 0 {
		return legacy
	}
	return filepath.Join(h, ".claude.json")
}

func readJSONFile(path string) (map[string]json.RawMessage, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseObject(string(b))
}

func parseObject(s string) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, errors.New("not a JSON object")
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

// keychainAccount is the account Claude Code files its item under: $USER, or
// claude-code-user when that is empty or has characters it rejects.
func keychainAccount() string {
	u := os.Getenv("USER")
	if u == "" {
		if h, err := home(); err == nil {
			u = filepath.Base(h)
		}
	}
	for _, r := range u {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			return "claude-code-user"
		}
	}
	if u == "" {
		return "claude-code-user"
	}
	return u
}

// StoreDir holds each account's saved CLI login where Claude Code keeps its
// login in a file rather than the macOS Keychain. Set once at startup.
var StoreDir string

// The file store stands in for the Keychain on Linux and Windows: the live
// "item" is Claude Code's credentials file, an account's is a file of ours.
func fileFor(service string) (string, error) {
	if service == liveService {
		h, err := home()
		if err != nil {
			return "", err
		}
		return filepath.Join(h, ".claude", ".credentials.json"), nil
	}
	if StoreDir == "" {
		return "", errors.New("clicreds: StoreDir not set")
	}
	return filepath.Join(StoreDir, "cli-logins", strings.TrimPrefix(service, storedService(""))+".json"), nil
}

func fileRead(service, _ string) (string, bool, error) {
	p, err := fileFor(service)
	if err != nil {
		return "", false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	return string(b), err == nil, err
}

// fileWrite replaces the file atomically, owner-only, through any symlink.
func fileWrite(service, _, data string) error {
	p, err := fileFor(service)
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".cdswitcher-tmp"
	if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func fileRemove(service, _ string) error {
	p, err := fileFor(service)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
