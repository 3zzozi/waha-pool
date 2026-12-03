# Service templates

`waha init` installs the daemon as a per-user background service. No administrator rights are needed. The files here are reference copies, generated from `internal/svcinstall/templates` (`go test ./internal/svcinstall -update`), for manual setups:

| OS | File | Installed to | Started with |
|---|---|---|---|
| Linux | `systemd/waha.service` | `~/.config/systemd/user/waha.service` | `systemctl --user enable --now waha.service` |
| macOS | `launchd/io.github.3zzozi.waha.plist` | `~/Library/LaunchAgents/` | `launchctl bootstrap gui/$(id -u) <file>` |
| Windows | `windows/waha-task.xml` | scheduled task "Waha Pool" (at logon) | `schtasks /Create /TN "Waha Pool" /XML <file> /F` |

Replace `/usr/local/bin/waha` (and on Windows `YOURPC\you`) with your real paths. All three restart the daemon if it crashes, and the daemon catches up on any jobs it missed while the machine was off.

On Linux, for the daemon to run while you're logged out, enable lingering once: `loginctl enable-linger $USER`.
