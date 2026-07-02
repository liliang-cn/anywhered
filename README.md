# anywhered

The daemon behind the **Anywhere** iOS app — it runs and controls AI coding agents
(Claude Code, Codex, Gemini CLI) and terminals on your machine, and streams them to
your phone over a token-authenticated WebSocket you control.

## Install

```sh
brew install liliang-cn/anywhere/anywhered
anywhered                 # start (binds :47823, prints a pairing QR)
anywhered service install # start at boot + auto-restart
anywhered pair            # reprint the pairing QR / link
anywhered install-hooks   # report terminal-run Claude Code to the app Inbox
```

Then pair the **Anywhere** app (App Store) by scanning the QR.

## Build from source

```sh
go build -o anywhered ./cmd/anywhered
```

MIT licensed.
