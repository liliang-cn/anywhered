package openclaw

import "strings"

// Silence alone cannot tell a broken agent from a busy one. A twenty-minute
// build sits between one PreToolUse and one PostToolUse and produces nothing in
// between; an agent retrying a failed API call produces nothing either. Both
// look identical in the event feed — and only one of them is worth waking
// someone up for.
//
// The difference is written on screen. Claude Code prints
//
//	✻ Waiting for API response · will retry in 2m 35s · check your network
//
// and fires no hook for it, while an agent that is genuinely working shows
// "(esc to interrupt)". Reading the tab settles it, and quoting the line back
// turns "可能是网络错误" into what is actually on the screen.

// statusLines is how much of the bottom of the screen counts as status. Claude
// Code's spinner, retry banner and permission prompt all sit within a few lines
// of the input box; anything higher is history.
const statusLines = 12

// screenKind is what a tab's visible text says about the agent in it.
type screenKind int

const (
	screenUnknown screenKind = iota // nothing recognisable; fall back to silence alone
	screenBusy                      // actively working: silence is expected, say nothing
	screenTrouble                   // a network/API problem it is retrying or has hit
	screenAsking                    // stopped at a prompt that never fired a hook
)

// screenMarks are matched case-insensitively anywhere in a line, and scanned
// from the bottom of the screen up so the most recent line wins.
var screenMarks = []struct {
	kind screenKind
	mark string
}{
	{screenTrouble, "waiting for api response"},
	{screenTrouble, "will retry in"},
	// A second phrasing, taken from the strings in the Claude Code binary rather
	// than from one screenshot: it prints both "will retry in" and "retrying in"
	// depending on what failed, and the first version of this list only knew one.
	{screenTrouble, "retrying in"},
	{screenTrouble, "check your network"},
	{screenTrouble, "api error"},
	{screenTrouble, "connection error"},
	{screenTrouble, "request timed out"},
	{screenTrouble, "overloaded"},
	{screenTrouble, "rate limit"},
	{screenTrouble, "internal server error"},
	{screenAsking, "what should claude do instead"},
	{screenAsking, "do you want to proceed"},
	{screenAsking, "do you want to make this edit"},
	// Last: an agent showing a permission prompt also shows the interrupt hint,
	// and the prompt is the more useful reading of the two.
	{screenBusy, "esc to interrupt"},
}

// readScreen classifies a tab's contents and returns the line that decided it,
// trimmed for quoting.
func readScreen(contents string) (screenKind, string) {
	lines := strings.Split(contents, "\n")
	best, bestLine := screenUnknown, ""
	// Only the bottom of the screen is the agent's live status. Further up is
	// output and the agent's own prose, which discusses retries and errors
	// constantly — this very session's terminal shows a log line reading
	// "retrying in 15s". Scanning the whole screen would read that as trouble.
	seen := 0
	for i := len(lines) - 1; i >= 0 && seen < statusLines; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		seen++
		lower := strings.ToLower(line)
		for _, m := range screenMarks {
			if !strings.Contains(lower, m.mark) {
				continue
			}
			// Trouble and prompts outrank "busy": a tab can show both at once.
			if best == screenUnknown || (best == screenBusy && m.kind != screenBusy) {
				best, bestLine = m.kind, tidy(line)
			}
			break
		}
		if best != screenUnknown && best != screenBusy {
			return best, bestLine
		}
	}
	return best, bestLine
}

// tidy strips the box-drawing and spinner characters the TUI decorates a line
// with, so it reads as a sentence in a chat message.
func tidy(line string) string {
	line = strings.Trim(line, "─│╭╮╰╯ ✻✽✢·*>❯ ")
	return strings.Join(strings.Fields(line), " ")
}
