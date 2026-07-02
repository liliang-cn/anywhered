package files

import (
	"os/exec"
	"strings"
)

// GitChanges returns `git status --porcelain` and the working-tree diff vs HEAD
// (staged + unstaged) for a directory. Returns ok=false if dir isn't a git repo.
func GitChanges(dir string) (status, diff string, ok bool) {
	abs, err := expand(dir)
	if err != nil {
		return "", "", false
	}
	if out, err := exec.Command("git", "-C", abs, "rev-parse", "--is-inside-work-tree").Output(); err != nil ||
		strings.TrimSpace(string(out)) != "true" {
		return "", "", false
	}
	st, _ := exec.Command("git", "-C", abs, "status", "--porcelain=v1").Output()
	// diff HEAD covers staged+unstaged tracked changes; untracked show in status.
	df, _ := exec.Command("git", "-C", abs, "diff", "HEAD").Output()
	return string(st), string(df), true
}
