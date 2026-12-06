// Package antigravity reads Antigravity usage from local session logs and
// fetches quota and rate limits from the local language server daemon.
// Nothing is sent to external services; only the local machine is read.
package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lavluda/cd-switcher/internal/harness"
)

var (
	ErrNotRunning = errors.New("Antigravity is not running")
	httpClient    = &http.Client{Timeout: 5 * time.Second}
)

// Bucket represents a quota limit bucket (e.g., weekly or 5-hour limit).
type Bucket struct {
	ID                string    `json:"bucketId"`
	Name              string    `json:"displayName"`
	Description       string    `json:"description"`
	Window            string    `json:"window"`
	RemainingFraction float64   `json:"remainingFraction"`
	ResetTime         time.Time `json:"-"`
	ResetTimeRaw      string    `json:"resetTime"`
}

// UsedPercent calculates the percentage of quota used.
func (b Bucket) UsedPercent() float64 {
	return (1.0 - b.RemainingFraction) * 100
}

// Group represents a collection of quota buckets sharing a limit.
type Group struct {
	Name        string   `json:"displayName"`
	Description string   `json:"description"`
	Buckets     []Bucket `json:"buckets"`
}

// QuotaSummary is the complete quota state for Antigravity models.
type QuotaSummary struct {
	Groups      []Group   `json:"groups"`
	Description string    `json:"description"`
	Name        string    `json:"name,omitempty"`
	Email       string    `json:"email,omitempty"`
	FetchedAt   time.Time `json:"fetchedAt"`
}

type daemonInfo struct {
	PID       int    `json:"pid"`
	HTTPSPort int    `json:"httpsPort"`
	HTTPPort  int    `json:"httpPort"`
	LSVersion string `json:"lsVersion"`
	CSRFToken string `json:"csrfToken"`
}

func findDaemon() (*daemonInfo, error) {
	daemonDir := filepath.Join(harness.AntigravityDir(), "daemon")
	entries, err := os.ReadDir(daemonDir)
	if err != nil {
		return nil, ErrNotRunning
	}
	type item struct {
		path    string
		modTime time.Time
	}
	var files []item
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "hub_") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p := filepath.Join(daemonDir, e.Name())
		if fi, err := e.Info(); err == nil {
			files = append(files, item{path: p, modTime: fi.ModTime()})
		}
	}
	if len(files) == 0 {
		return nil, ErrNotRunning
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.After(files[j].modTime)
	})

	for _, f := range files {
		b, err := os.ReadFile(f.path)
		if err != nil {
			continue
		}
		var d daemonInfo
		if err := json.Unmarshal(b, &d); err == nil && d.HTTPPort > 0 {
			return &d, nil
		}
	}
	return nil, ErrNotRunning
}

// FetchQuota queries the local Antigravity language server daemon for live limits.
func FetchQuota(ctx context.Context) (QuotaSummary, error) {
	d, err := findDaemon()
	if err != nil {
		return QuotaSummary{}, err
	}

	url := fmt.Sprintf("http://127.0.0.1:%d/exa.language_server_pb.LanguageServerService/RetrieveUserQuotaSummary", d.HTTPPort)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader([]byte("{}")))
	if err != nil {
		return QuotaSummary{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if d.CSRFToken != "" {
		req.Header.Set("x-codeium-csrf-token", d.CSRFToken)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return QuotaSummary{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return QuotaSummary{}, fmt.Errorf("antigravity quota HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var raw struct {
		Response struct {
			Groups      []Group `json:"groups"`
			Description string  `json:"description"`
		} `json:"response"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return QuotaSummary{}, err
	}

	summary := QuotaSummary{
		Groups:      raw.Response.Groups,
		Description: raw.Response.Description,
		FetchedAt:   time.Now(),
	}

	for gi := range summary.Groups {
		for bi := range summary.Groups[gi].Buckets {
			b := &summary.Groups[gi].Buckets[bi]
			if b.ResetTimeRaw != "" {
				if t, err := time.Parse(time.RFC3339, b.ResetTimeRaw); err == nil {
					b.ResetTime = t
				}
			}
		}
	}

	loadIdentity(&summary)
	return summary, nil
}

func loadIdentity(s *QuotaSummary) {
	tokenFile := filepath.Join(harness.Home(), ".gemini", "jetski-standalone-oauth-token")
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		return
	}
	var t struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(b, &t); err != nil || t.IDToken == "" {
		return
	}
	parts := strings.Split(t.IDToken, ".")
	if len(parts) < 2 {
		return
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return
	}
	var claims struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if err := json.Unmarshal(payload, &claims); err == nil {
		s.Name = claims.Name
		s.Email = claims.Email
	}
}

// Row represents token and request usage for a session.
type Row struct {
	At         time.Time
	Model      string
	Project    string
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	Cost       float64
}

type transcriptFileCache struct {
	offset int64
	rows   []Row
}

var (
	scanMu          sync.Mutex
	transcriptCache = map[string]*transcriptFileCache{}
	projectsDBMod   time.Time
	projectsDBSize  int64
	projectsCache   map[string]string
	markPlannerResp = []byte(`"PLANNER_RESPONSE"`)
)

// ReadSessions reads token usage from Antigravity transcript logs updated since the given time.
// Files are read incrementally by byte offset so only newly appended turns are parsed.
func ReadSessions(since time.Time) ([]Row, error) {
	brainDir := filepath.Join(harness.AntigravityDir(), "brain")
	if _, err := os.Stat(brainDir); err != nil {
		return nil, nil
	}

	scanMu.Lock()
	defer scanMu.Unlock()

	projects := loadProjectsCached()

	var rows []Row
	_ = filepath.WalkDir(brainDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if filepath.Base(p) != "transcript.jsonl" {
			return nil
		}
		fi, err := d.Info()
		if err != nil || fi.ModTime().Before(since) {
			delete(transcriptCache, p)
			return nil
		}

		convoID := extractConvoID(p, brainDir)
		proj := projects[convoID]
		if proj == "" {
			proj = "Antigravity"
		}

		tc := transcriptCache[p]
		if tc != nil && fi.Size() < tc.offset {
			tc = nil
		}
		if tc == nil {
			tc = &transcriptFileCache{}
			transcriptCache[p] = tc
		}
		if fi.Size() > tc.offset {
			newRows, newOffset := parseTranscriptAt(p, proj, tc.offset)
			tc.offset = newOffset
			tc.rows = append(tc.rows, newRows...)
		}
		for _, r := range tc.rows {
			if !r.At.Before(since) {
				r.Project = proj
				rows = append(rows, r)
			}
		}
		return nil
	})

	return rows, nil
}

func extractConvoID(path, brainDir string) string {
	rel, err := filepath.Rel(brainDir, path)
	if err != nil {
		return ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) > 0 {
		return parts[0]
	}
	return ""
}

func parseTranscript(path, project string, since time.Time) []Row {
	rows, _ := parseTranscriptAt(path, project, 0)
	out := rows[:0]
	for _, r := range rows {
		if !r.At.Before(since) {
			out = append(out, r)
		}
	}
	return out
}

func parseTranscriptAt(path, project string, offset int64) ([]Row, int64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, offset
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, offset
		}
	}

	var rows []Row
	r := bufio.NewReaderSize(f, 256<<10)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			offset += int64(len(line))
			if bytes.Contains(line, markPlannerResp) {
				if row, ok := parseTranscriptLine(line, project); ok {
					rows = append(rows, row)
				}
			}
		} else if err != nil && len(line) > 0 {
			// Final line without trailing newline (if complete JSON)
			if bytes.Contains(line, markPlannerResp) {
				if row, ok := parseTranscriptLine(line, project); ok {
					offset += int64(len(line))
					rows = append(rows, row)
				}
			}
		}
		if err != nil {
			break
		}
	}
	return rows, offset
}

func parseTranscriptLine(line []byte, project string) (Row, bool) {
	var d struct {
		Type            string `json:"type"`
		CreatedAt       string `json:"created_at"`
		Model           string `json:"model"`
		InputTokens     int64  `json:"input_tokens"`
		CacheReadTokens int64  `json:"cache_read_tokens"`
		OutputTokens    int64  `json:"output_tokens"`
	}
	if err := json.Unmarshal(line, &d); err != nil || d.Type != "PLANNER_RESPONSE" {
		return Row{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, d.CreatedAt)
	if err != nil {
		t, err = time.Parse(time.RFC3339, d.CreatedAt)
		if err != nil {
			return Row{}, false
		}
	}
	model := d.Model
	if model == "" {
		model = "gemini-3.8-flash"
	}
	// input_tokens already counts the cached prompt (each turn's cache read is
	// about the previous turn's input), so bill and count only the rest as new input.
	uncached := max(d.InputTokens-d.CacheReadTokens, 0)
	cost, _ := Cost(model, uncached, d.OutputTokens, d.CacheReadTokens)
	return Row{
		At:        t,
		Model:     model,
		Project:   project,
		Input:     uncached,
		Output:    d.OutputTokens,
		CacheRead: d.CacheReadTokens,
		Cost:      cost,
	}, true
}

func loadProjectsCached() map[string]string {
	db := filepath.Join(harness.AntigravityDir(), "conversation_summaries.db")
	info, err := os.Stat(db)
	if err != nil {
		return map[string]string{}
	}
	if projectsCache != nil && projectsDBSize == info.Size() && projectsDBMod.Equal(info.ModTime()) {
		return projectsCache
	}
	projectsCache = loadProjects()
	projectsDBSize = info.Size()
	projectsDBMod = info.ModTime()
	return projectsCache
}

func loadProjects() map[string]string {
	projects := map[string]string{}
	db := filepath.Join(harness.AntigravityDir(), "conversation_summaries.db")
	if _, err := os.Stat(db); err != nil {
		return projects
	}
	bin := sqliteBin()
	if bin == "" {
		return projects
	}
	q := "SELECT conversation_id, title, workspace_uris FROM conversation_summaries;"
	cmd := exec.Command(bin, "-readonly", "-json", db, q)
	out, err := cmd.Output()
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return projects
	}
	var records []struct {
		ID            string `json:"conversation_id"`
		Title         string `json:"title"`
		WorkspaceURIs string `json:"workspace_uris"`
	}
	if err := json.Unmarshal(out, &records); err != nil {
		return projects
	}
	for _, r := range records {
		proj := ""
		if r.WorkspaceURIs != "" {
			var uris []string
			if err := json.Unmarshal([]byte(r.WorkspaceURIs), &uris); err == nil && len(uris) > 0 {
				u := uris[0]
				u = strings.TrimPrefix(u, "file://")
				proj = filepath.Base(u)
			}
		}
		if proj == "" || proj == "." || proj == "/" {
			if r.Title != "" {
				proj = r.Title
			} else {
				proj = "Antigravity"
			}
		}
		projects[r.ID] = proj
	}
	return projects
}

func sqliteBin() string {
	for _, p := range []string{"/usr/bin/sqlite3", "/opt/homebrew/bin/sqlite3"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath("sqlite3"); err == nil {
		return p
	}
	return ""
}

// Cost estimates the cost of a turn based on standard Gemini API pricing.
func Cost(model string, in, out, cacheRead int64) (float64, bool) {
	var inRate, outRate, cacheRate float64
	switch {
	case strings.Contains(model, "pro"):
		inRate, outRate, cacheRate = 1.25, 5.00, 0.3125
	case strings.Contains(model, "lite"):
		inRate, outRate, cacheRate = 0.0375, 0.15, 0.01
	default:
		// Flash models and default
		inRate, outRate, cacheRate = 0.075, 0.30, 0.01875
	}
	cost := (float64(in)*inRate + float64(out)*outRate + float64(cacheRead)*cacheRate) / 1e6
	return cost, true
}
