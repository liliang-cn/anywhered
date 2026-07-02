package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/liliang-cn/anywhered/internal/config"
)

// service.go — keep anywhered alive across SSH/app disconnects.
//
//   anywhered start    run the daemon detached in the background (PID + log file)
//   anywhered stop     stop the backgrounded daemon
//   anywhered status   is it running?
//   anywhered service install|uninstall   register a boot-start service
//                                         (macOS launchd / Linux systemd --user)

func pidPath() string {
	dir, _ := config.DefaultDir()
	return filepath.Join(dir, "anywhered.pid")
}

func logPath() string {
	dir, _ := config.DefaultDir()
	return filepath.Join(dir, "anywhered.log")
}

func readPID() (int, bool) {
	b, err := os.ReadFile(pidPath())
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false
	}
	return pid, true
}

func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// Signal 0 probes for existence without affecting the process.
	return proc.Signal(syscall.Signal(0)) == nil
}

// startBackground re-execs this binary detached (own session, stdio → log file)
// so it survives the launching terminal / SSH session closing.
func startBackground() {
	if pid, ok := readPID(); ok && processAlive(pid) {
		fmt.Printf("anywhered already running (pid %d)\n", pid)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start: %v\n", err)
		os.Exit(1)
	}
	if dir, derr := config.DefaultDir(); derr == nil {
		_ = os.MkdirAll(dir, 0o755)
	}
	lf, err := os.OpenFile(logPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "start: open log: %v\n", err)
		os.Exit(1)
	}
	defer lf.Close()

	// Forward any extra args (e.g. `anywhered start --addr :47999`) to the
	// foreground server the child runs.
	cmd := exec.Command(exe, os.Args[2:]...)
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // detach from the controlling terminal
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "start: %v\n", err)
		os.Exit(1)
	}
	pid := cmd.Process.Pid // capture before Release (Release may invalidate the handle)
	_ = os.WriteFile(pidPath(), []byte(strconv.Itoa(pid)), 0o644)
	_ = cmd.Process.Release()
	fmt.Printf("anywhered started in background (pid %d)\n", pid)
	fmt.Printf("logs:  %s\n", logPath())
	fmt.Printf("stop:  anywhered stop\n")
}

func stopBackground() {
	pid, ok := readPID()
	if !ok || !processAlive(pid) {
		fmt.Println("anywhered is not running")
		_ = os.Remove(pidPath())
		return
	}
	proc, _ := os.FindProcess(pid)
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		fmt.Fprintf(os.Stderr, "stop: %v\n", err)
		os.Exit(1)
	}
	_ = os.Remove(pidPath())
	fmt.Printf("stopped anywhered (pid %d)\n", pid)
}

func statusBackground() {
	if pid, ok := readPID(); ok && processAlive(pid) {
		fmt.Printf("anywhered is running in the background (pid %d)\n", pid)
		fmt.Printf("logs: %s\n", logPath())
		return
	}
	// Launchd/systemd-managed instances don't write our pidfile — detect them.
	if pid, ok := serviceRunningPID(); ok {
		fmt.Printf("anywhered is running as a boot service (pid %d)\n", pid)
		fmt.Printf("logs: %s\n", logPath())
		return
	}
	fmt.Println("anywhered is not running")
}

// serviceRunningPID returns the pid of a launchd/systemd-managed instance, if any.
func serviceRunningPID() (int, bool) {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("launchctl", "list", launchdLabel).Output()
		if err != nil {
			return 0, false
		}
		// `launchctl list <label>` prints a dict with a "PID" = <n>; line.
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "\"PID\"") {
				fields := strings.Fields(strings.NewReplacer("=", " ", ";", " ").Replace(line))
				if len(fields) >= 2 {
					if pid, perr := strconv.Atoi(fields[len(fields)-1]); perr == nil {
						return pid, true
					}
				}
			}
		}
	case "linux":
		out, err := exec.Command("systemctl", "--user", "show", "anywhered.service", "-p", "MainPID", "--value").Output()
		if err != nil {
			return 0, false
		}
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(out))); perr == nil && pid > 0 {
			return pid, true
		}
	}
	return 0, false
}

// runService dispatches `anywhered service <install|uninstall>`.
func runService(args []string) {
	action := ""
	if len(args) > 0 {
		action = args[0]
	}
	switch action {
	case "install":
		installService()
	case "uninstall":
		uninstallService()
	default:
		fmt.Println("usage: anywhered service install | uninstall")
		os.Exit(2)
	}
}

// servicePATH builds a PATH for the boot service: launchd/systemd start with a
// minimal PATH, so agents like `claude`/`codex` wouldn't be found. We prepend
// the common install dirs plus whatever PATH the installing shell had.
func servicePATH() string {
	parts := []string{
		"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin",
	}
	if home, err := os.UserHomeDir(); err == nil {
		parts = append([]string{filepath.Join(home, ".local", "bin")}, parts...)
	}
	if cur := os.Getenv("PATH"); cur != "" {
		parts = append(parts, cur)
	}
	// De-dup while preserving order.
	seen := map[string]bool{}
	var out []string
	for _, p := range parts {
		for _, x := range strings.Split(p, ":") {
			if x != "" && !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		}
	}
	return strings.Join(out, ":")
}

func installService() {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "service: %v\n", err)
		os.Exit(1)
	}
	switch runtime.GOOS {
	case "darwin":
		installLaunchd(exe)
	case "linux":
		installSystemd(exe)
	default:
		fmt.Fprintf(os.Stderr, "service install: unsupported OS %q\n", runtime.GOOS)
		os.Exit(1)
	}
}

func uninstallService() {
	switch runtime.GOOS {
	case "darwin":
		uninstallLaunchd()
	case "linux":
		uninstallSystemd()
	default:
		fmt.Fprintf(os.Stderr, "service uninstall: unsupported OS %q\n", runtime.GOOS)
		os.Exit(1)
	}
}

// ---- macOS launchd ----

const launchdLabel = "com.anywhere.anywhered"

func launchdPlistPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
}

func installLaunchd(exe string) {
	plistPath := launchdPlistPath()
	_ = os.MkdirAll(filepath.Dir(plistPath), 0o755)

	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>%s</string>
    <key>StandardErrorPath</key>
    <string>%s</string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>%s</string>
    </dict>
</dict>
</plist>
`, launchdLabel, exe, logPath(), logPath(), servicePATH())

	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "service: write plist: %v\n", err)
		os.Exit(1)
	}
	// Reload: unload first (ignore errors), then load with -w to enable at boot.
	_ = exec.Command("launchctl", "unload", plistPath).Run()
	if out, err := exec.Command("launchctl", "load", "-w", plistPath).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "service: launchctl load: %v\n%s\n", err, out)
		os.Exit(1)
	}
	fmt.Printf("Installed boot service (launchd): %s\n", plistPath)
	fmt.Println("anywhered will now start at login and restart if it crashes.")
	fmt.Printf("logs:      %s\n", logPath())
	fmt.Println("uninstall: anywhered service uninstall")
}

func uninstallLaunchd() {
	plistPath := launchdPlistPath()
	_ = exec.Command("launchctl", "unload", plistPath).Run()
	if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "service: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("Removed boot service (launchd).")
}

// ---- Linux systemd (user unit) ----

func systemdUnitPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "systemd", "user", "anywhered.service")
}

func installSystemd(exe string) {
	unitPath := systemdUnitPath()
	_ = os.MkdirAll(filepath.Dir(unitPath), 0o755)

	unit := fmt.Sprintf(`[Unit]
Description=anywhere daemon (run AI coding agents from the anywhere app)
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=%s
Restart=always
RestartSec=3
Environment=PATH=%s

[Install]
WantedBy=default.target
`, exe, servicePATH())

	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "service: write unit: %v\n", err)
		os.Exit(1)
	}
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	if out, err := exec.Command("systemctl", "--user", "enable", "--now", "anywhered.service").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "service: systemctl enable: %v\n%s\n", err, out)
		os.Exit(1)
	}
	fmt.Printf("Installed boot service (systemd --user): %s\n", unitPath)
	fmt.Println("anywhered will now start at login and restart if it crashes.")
	fmt.Println("Tip: run `loginctl enable-linger $USER` to keep it running after you log out.")
	fmt.Println("uninstall: anywhered service uninstall")
}

func uninstallSystemd() {
	_ = exec.Command("systemctl", "--user", "disable", "--now", "anywhered.service").Run()
	if err := os.Remove(systemdUnitPath()); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "service: %v\n", err)
		os.Exit(1)
	}
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	fmt.Println("Removed boot service (systemd --user).")
}
