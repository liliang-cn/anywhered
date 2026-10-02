// Command anywhered is the anywhere daemon: it runs AI coding agents (Claude
// Code, Codex, ...) locally and exposes them over a WebSocket bridge bound to
// loopback. The phone reaches it through an SSH port-forward; SSH keys provide
// authentication and encryption, so the daemon itself carries no auth/TLS.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"

	"github.com/mdp/qrterminal/v3"

	"github.com/liliang-cn/agentexec"

	"github.com/liliang-cn/anywhered/internal/checkpoints"
	"github.com/liliang-cn/anywhered/internal/config"
	"github.com/liliang-cn/anywhered/internal/events"
	"github.com/liliang-cn/anywhered/internal/inbox"
	"github.com/liliang-cn/anywhered/internal/mcpbridge"
	"github.com/liliang-cn/anywhered/internal/mcpserver"
	"github.com/liliang-cn/anywhered/internal/openclaw"
	"github.com/liliang-cn/anywhered/internal/orchestrator"
	"github.com/liliang-cn/anywhered/internal/provider"
	"github.com/liliang-cn/anywhered/internal/push"
	"github.com/liliang-cn/anywhered/internal/replies"
	"github.com/liliang-cn/anywhered/internal/server"
	"github.com/liliang-cn/anywhered/internal/store"
	"github.com/liliang-cn/anywhered/internal/termsession"
	"path/filepath"
)

func main() {
	// `anywhered help|--help|-h` — print usage and exit. (Subcommands are
	// dispatched manually before flag.Parse, so the default flag usage alone
	// wouldn't list them.)
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "help", "--help", "-h":
			printUsage()
			return
		}
	}

	// Subcommand: the claude-code provider launches `anywhered mcp-bridge
	// --socket <uds>` as its MCP server; it bridges MCP stdio to the per-run
	// tool server (human.await).
	if len(os.Args) > 1 && os.Args[1] == "mcp-bridge" {
		fs := flag.NewFlagSet("mcp-bridge", flag.ExitOnError)
		socket := fs.String("socket", os.Getenv("AAS_TOOL_SOCKET"), "tool server UDS path")
		_ = fs.Parse(os.Args[2:])
		if *socket == "" {
			fmt.Fprintln(os.Stderr, "mcp-bridge: --socket or AAS_TOOL_SOCKET required")
			os.Exit(2)
		}
		if err := mcpbridge.Run(context.Background(), *socket); err != nil {
			log.Fatalf("mcp-bridge: %v", err)
		}
		return
	}

	// Subcommand: `anywhered mcp` — expose the running agents as MCP tools, so a
	// chat assistant can list them and send them instructions in plain language.
	// Spawned by the MCP client (e.g. `openclaw mcp add anywhered -- anywhered mcp`),
	// so it talks to the daemon over its loopback API.
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		base := os.Getenv("ANYWHERE_DAEMON_URL")
		if base == "" {
			base = "http://127.0.0.1:47823"
		}
		tok, _ := config.Token()
		if err := mcpserver.New(base, tok).Run(context.Background()); err != nil {
			log.Fatalf("mcp: %v", err)
		}
		return
	}

	// Subcommand: `anywhered hook <Event>` — invoked by Claude Code hooks to
	// report agent events into the unified inbox.
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		name, agent := "", "claude-code"
		if len(os.Args) > 2 {
			name = os.Args[2]
		}
		if len(os.Args) > 3 && os.Args[3] != "" {
			agent = os.Args[3] // e.g. "codex"
		}
		runHook(name, agent)
		return
	}

	// Subcommand: `anywhered install-hooks` — merge hooks into ~/.claude/settings.json.
	if len(os.Args) > 1 && os.Args[1] == "install-hooks" {
		if err := installHooks(); err != nil {
			log.Fatalf("install-hooks: %v", err)
		}
		return
	}

	// Lifecycle subcommands: keep the daemon alive across SSH/app disconnects.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "start":
			startBackground()
			return
		case "stop":
			stopBackground()
			return
		case "status":
			statusBackground()
			return
		case "service":
			runService(os.Args[2:])
			return
		}
	}

	// Subcommand: `anywhered pair [-6]` — reprint the pairing QR and exit.
	// `-6` carries the LAN IPv6 (ULA) instead of IPv4, to test local v6.
	if len(os.Args) > 1 && os.Args[1] == "pair" {
		token, _ := config.Token()
		host := config.LANIP()
		if len(os.Args) > 2 {
			switch os.Args[2] {
			case "-6":
				if v6 := config.LANIP6(); v6 != "" {
					host = v6
				} else {
					fmt.Println("no LAN IPv6 found; falling back to IPv4")
				}
			case "-ts":
				if ts := config.TailscaleIP(); ts != "" {
					host = ts
				} else {
					fmt.Println("Tailscale not up (no 100.x address); falling back to LAN IPv4")
				}
			}
		}
		printPairingQR(host, "47823", token)
		return
	}

	// Empty host => dual-stack: Go binds [::] with V6ONLY off, so the daemon
	// accepts both IPv4 and IPv6 on the LAN.
	addr := flag.String("addr", ":47823", "listen address (empty host = dual-stack v4+v6 on the LAN)")
	flag.Parse()

	// Every agent CLI on PATH, not a fixed three: the daemon runs whatever this
	// machine has, and agentexec knows how to drive and parse each of them.
	reg := provider.Discovered(agentexec.Discover(nil))
	// Persistence: runs survive restarts (as read-only history; resume via
	// provider session id). Stored under ~/.anywhere/runs.
	var st *store.Store
	if dir, derr := config.DefaultDir(); derr == nil {
		if s, serr := store.New(filepath.Join(dir, "runs")); serr == nil {
			st = s
		} else {
			log.Printf("persistence disabled: %v", serr)
		}
	}

	cps := checkpoints.New()
	mgr := orchestrator.NewManager(reg, events.NewBus(), cps, st)
	if st != nil {
		if loaded, lerr := st.LoadAll(); lerr == nil {
			mgr.Restore(loaded)
			fmt.Printf("restored %d past run(s) from disk\n", len(loaded))
		}
	}

	// Push notifications: device-token registry always works; APNs sending is
	// enabled only when ANYWHERE_APNS_* env vars are set.
	var pusher *push.Sender
	if dir, derr := config.DefaultDir(); derr == nil {
		if p, perr := push.NewFromEnv(dir); perr == nil {
			pusher = p
			mgr.SetNotifier(pusher)
		}
	}

	token, _ := config.Token()
	term := termsession.NewManager()
	// Persist the inbox so Local sessions survive a daemon restart.
	inboxPath := ""
	if dir, derr := config.DefaultDir(); derr == nil {
		inboxPath = filepath.Join(dir, "inbox.json")
		inbox.EnsureDir(inboxPath)
	}
	ib := inbox.New(inboxPath)
	// Answers waiting to reach a terminal-run agent, shared by the app and any
	// chat relay; the Stop hook drains it.
	replyQueue := replies.New()
	srv := server.New(mgr, cps, term, pusher, ib, replyQueue, token)

	// Optional OpenClaw relay: mirrors agent events into a chat channel (WeChat,
	// Telegram, ...) and routes your replies back. Absent config = disabled.
	if dir, derr := config.DefaultDir(); derr == nil {
		ocPath := filepath.Join(dir, "openclaw.json")
		occfg, enabled, oerr := openclaw.LoadConfig(ocPath)
		switch {
		case oerr != nil:
			fmt.Printf("openclaw relay DISABLED: %v\n", oerr)
		case enabled:
			relay := openclaw.NewRelay(occfg, ib)
			// Runs the daemon started itself have no hook to report through, so
			// their start, end and questions are handed to the relay directly.
			mgr.SetLifecycle(func(run orchestrator.RunInfo, typ string, payload map[string]any) {
				if ev, ok := openclaw.FromRun(run.ID, run.Provider, run.Cwd, run.Prompt, typ, payload); ok {
					relay.Feed(ev)
				}
			})
			go relay.Run(context.Background())
			fmt.Println("openclaw relay enabled (notifications; replies go through the MCP tools)")
		default:
			// Say it. A missing config used to disable every notification in
			// silence — the daemon looked healthy, the agents kept working, and
			// nothing ever arrived. Losing the file is exactly how that happens,
			// and there was no way to tell from the log that it had.
			fmt.Printf("openclaw relay DISABLED: no %s — chat notifications are off\n", ocPath)
		}
	}

	mux := http.NewServeMux()
	mux.Handle("/", srv.Handler())

	fmt.Printf("anywhered listening on %s · providers: %v\n", *addr, reg.Names())
	_, portStr, _ := net.SplitHostPort(*addr)
	if portStr == "" {
		portStr = "47823"
	}
	// The MCP-over-HTTP transport calls back into this daemon; tell it where.
	srv.SetPort(portStr)
	// Default is plain LAN pairing. Tailscale is purely optional: only hint at
	// it when a tailnet address is actually present, and only as an opt-in.
	printPairingQR(config.LANIP(), portStr, token)
	if ts := config.TailscaleIP(); ts != "" {
		fmt.Printf("Tailscale detected (%s) — for access outside this LAN, run: anywhered pair -ts\n\n", ts)
	}

	log.Fatal(http.ListenAndServe(*addr, mux))
}

// printUsage prints the full command reference (the manual subcommand dispatch
// means flag's default usage can't list these on its own).
func printUsage() {
	fmt.Print(`anywhered — daemon to run and control AI coding agents from the anywhere app

Usage:
  anywhered [--addr <host:port>]   Start the daemon (default :47823, dual-stack
                                   v4+v6) and print a pairing QR.

Commands:
  start               Run the daemon in the background (survives closing the
                      terminal / SSH session). Logs to ~/.anywhere/anywhered.log.
  stop                Stop the backgrounded daemon.
  status              Show whether the daemon is running.
  service install     Start at boot + auto-restart (macOS launchd / Linux
                      systemd --user). The recommended way to keep it always on.
  service uninstall   Remove the boot service.
  pair                Reprint the pairing QR (LAN IPv4).
  pair -6             Pairing QR using the LAN IPv6 (ULA) address.
  pair -ts            Pairing QR using the Tailscale address (reachable off-LAN).
  install-hooks       Add Claude Code hooks to ~/.claude/settings.json so
                      terminal-run agents report to the app Inbox.
  help, --help, -h    Show this help.

Internal (invoked automatically, not for manual use):
  hook <Event>            Called by the installed Claude Code hooks.
  mcp-bridge --socket <s> Per-run MCP bridge for human-in-the-loop approvals.

Flags:
  --addr <host:port>  Listen address (default ":47823"; empty host = dual-stack).

Data:
  ~/.anywhere/        Persistent pairing token, run history, push registry.

Docs: https://github.com/liliang-cn/anywhere
`)
}

// printPairingQR renders a compact (half-block) QR plus a copyable pairing link
// carrying host, port, and token. The app accepts either (scan or paste link).
func printPairingQR(host, port, token string) {
	v := url.Values{}
	v.Set("host", host)
	v.Set("port", port)
	v.Set("token", token)
	link := "anywhere://pair?" + v.Encode()

	fmt.Println("\nScan to pair (or copy the link below):")
	qrterminal.GenerateWithConfig(link, qrterminal.Config{
		Level:          qrterminal.L,
		Writer:         os.Stdout,
		HalfBlocks:     true, // half the height — much smaller in the terminal
		BlackChar:      qrterminal.BLACK_BLACK,
		WhiteChar:      qrterminal.WHITE_WHITE,
		BlackWhiteChar: qrterminal.BLACK_WHITE,
		WhiteBlackChar: qrterminal.WHITE_BLACK,
		QuietZone:      1,
	})
	fmt.Printf("\nPairing link (copy & paste into the app):\n%s\n\n", link)
}
