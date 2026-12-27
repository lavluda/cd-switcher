//go:build windows

package claude

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v3/process"
)

// dataDir resolves %APPDATA%\Claude.
func dataDir() (string, error) {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		appData = filepath.Join(home, "AppData", "Roaming")
	}
	return filepath.Join(appData, "Claude"), nil
}

// isClaudeDesktopProcess reports whether a process belongs to Claude Desktop
// rather than the bundled "claude" CLI (Claude Code), which shares the same
// executable name. Without excluding the CLI, a running Claude Code session
// would make Quit() wait forever and abort every switch. Its path identifies
// it: a "claude-code" directory (npm, or bundled with Desktop), ~\.local (the
// native installer) or an Anthropic.ClaudeCode package (WinGet). Desktop's
// helpers are claude.exe too; any other name is another vendor's program.
func isClaudeDesktopProcess(name, exe string) bool {
	if !strings.EqualFold(name, "claude.exe") {
		return false
	}
	lower := strings.ToLower(exe)
	return !strings.Contains(lower, "claude-code") &&
		!strings.Contains(lower, "claudecode") &&
		!strings.Contains(lower, `\.local\`)
}

// requestQuit asks Claude to close gracefully.
func requestQuit() error {
	return taskkill()
}

// forceQuit force-terminates Claude and its children.
func forceQuit() error {
	return taskkill("/T", "/F")
}

// taskkill runs taskkill on each Claude Desktop process. By image name it
// would also hit Claude Code. Its errors are ignored: helper processes have
// no window to close, and Quit watches for the exit itself.
func taskkill(flags ...string) error {
	procs, err := process.Processes()
	if err != nil {
		return err
	}
	for _, p := range procs {
		name, err := p.Name()
		if err != nil {
			continue
		}
		exe, _ := p.Exe()
		if isClaudeDesktopProcess(name, exe) {
			_ = exec.Command("taskkill", append([]string{"/PID", strconv.Itoa(int(p.Pid))}, flags...)...).Run()
		}
	}
	return nil
}

// launch starts Claude Desktop. The installer drops a versioned exe under
// %LOCALAPPDATA%\AnthropicClaude\app-<ver>\claude.exe behind a stub
// %LOCALAPPDATA%\AnthropicClaude\claude.exe; we prefer the stub and fall back
// to the newest app-* directory.
func launch() error {
	exe := findExecutable()
	if exe == "" {
		// Last resort: let the shell resolve a registered "claude" command.
		return exec.Command("cmd", "/C", "start", "", "claude.exe").Start()
	}
	return exec.Command(exe).Start()
}

func launchAt(dir string) error {
	exe := findExecutable()
	if exe == "" {
		return exec.Command("cmd", "/C", "start", "", "claude.exe", "--user-data-dir="+dir).Start()
	}
	return exec.Command(exe, "--user-data-dir="+dir).Start()
}

func findExecutable() string {
	local := os.Getenv("LOCALAPPDATA")
	if local == "" {
		return ""
	}
	root := filepath.Join(local, "AnthropicClaude")

	stub := filepath.Join(root, "claude.exe")
	if _, err := os.Stat(stub); err == nil {
		return stub
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	var newest string
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "app-") {
			continue
		}
		candidate := filepath.Join(root, e.Name(), "claude.exe")
		if _, err := os.Stat(candidate); err == nil {
			// Lexical max of app-<ver> is a good-enough "newest".
			if e.Name() > filepath.Base(filepath.Dir(newest)) {
				newest = candidate
			}
		}
	}
	return newest
}

// mainLogPath is where Claude Desktop writes its main-process log.
func mainLogPath() (string, error) {
	dir, err := dataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "logs", "main.log"), nil
}
