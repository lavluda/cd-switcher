package claude

import "testing"

// Claude Code's own installers put claude.exe in folders that never mention
// "claude-code". Counting it as Desktop would kill the user's sessions.
func TestIsClaudeDesktopProcessWindows(t *testing.T) {
	cases := []struct {
		exe  string
		want bool
	}{
		{`C:\Users\x\AppData\Local\AnthropicClaude\app-1.2.3\claude.exe`, true},
		{`C:\Program Files\WindowsApps\Claude_1.2.3.0_x64__pzs8sxrjxfjjc\app\Claude.exe`, true},
		{"", true}, // with no readable path the name decides
		{`C:\Users\x\.local\bin\claude.exe`, false},
		{`C:\Users\x\.local\share\claude\versions\2.1.330\claude.exe`, false},
		{`C:\Users\x\AppData\Local\Microsoft\WinGet\Packages\Anthropic.ClaudeCode_x\claude.exe`, false},
	}
	for _, tc := range cases {
		if got := isClaudeDesktopProcess("claude.exe", tc.exe); got != tc.want {
			t.Errorf("%s = %v, want %v", tc.exe, got, tc.want)
		}
	}
}

// Quit kills what matches, so another vendor's Claude tool must not.
func TestLookalikesAreNotClaudeDesktopWindows(t *testing.T) {
	for _, name := range []string{"ClaudeUsage.exe", "claude-monitor.exe", "Claude Usage.exe"} {
		if isClaudeDesktopProcess(name, `C:\Program Files\Tool\`+name) || isClaudeDesktopProcess(name, "") {
			t.Errorf("%s counted as Claude Desktop", name)
		}
	}
}
