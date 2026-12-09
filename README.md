# wechat-ilink-cli

`wechat-ilink` is a zero-CGO Go CLI and background long-polling daemon for personal WeChat messaging over the WeChat iLink Bot HTTPS API (`ilinkai.weixin.qq.com`).

A background daemon (`wechat-ilink daemon`) polls inbound messages from a single authorized WeChat owner, extracts text, quote context, and server-side voice transcriptions, decrypts media attachments to local disk, stores state in SQLite, and optionally runs a shell hook when new messages arrive. Scripts and AI agents read and reply through standalone CLI subcommands (`read`, `send`, `send-file`, `typing`, `status`).

## Installation

Install with `go install` (requires Go 1.26+):

```bash
go install github.com/pku-zhb/wechat-ilink-cli/cmd/wechat-ilink@latest
```

Or build a static binary from source:

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ~/.local/bin/wechat-ilink ./cmd/wechat-ilink
```

## Quickstart

1. **Authenticate via terminal QR code**:

   ```bash
   wechat-ilink login
   ```

   Scan the rendered QR code in WeChat and confirm login. This writes `~/.config/wechat-ilink/config.toml` (`0600`) and `~/.local/state/wechat-ilink/bot.token` (`0600`).

2. **Start the receiver daemon**:

   ```bash
   wechat-ilink daemon
   ```

   Send one message from WeChat to the bot after binding so the daemon caches an initial `context_token` required for outbound messages and typing indicators.

3. **Read and send messages**:

   ```bash
   # Read unread messages (marks returned messages as read)
   wechat-ilink read --unread

   # Show the "Typing..." indicator in WeChat
   wechat-ilink typing

   # Send a text message via stdin
   wechat-ilink send <<'EOF'
   Build succeeded. Sending the report next.
   EOF

   # Encrypt and send an image or file attachment
   wechat-ilink send-file ./report.pdf --caption "Weekly report"

   # Check daemon state, queue counts, and proactive message quota
   wechat-ilink status
   ```

## Authentication

`wechat-ilink login` requests an iLink bot QR code, renders it in the terminal using UTF-8 half-block characters (along with the fallback QR URL), and polls until confirmed. Expired QR codes are automatically refreshed up to 3 times.

```bash
wechat-ilink login [flags]
```

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--config <path>` | `~/.config/wechat-ilink/config.toml` | Path to `config.toml` to create or update |
| `--state-dir <dir>` | `~/.local/state/wechat-ilink` | Directory for SQLite state, media, and `bot.token` |
| `--base-url <url>` | `https://ilinkai.weixin.qq.com` | WeChat iLink API base URL |
| `--bot-type <id>` | `3` | iLink `bot_type` parameter for QR login |
| `--timeout <dur>` | `5m` | Maximum wait time for QR confirmation |

### Bot Token Resolution

`login` never writes the plaintext token into `config.toml`. At runtime, `wechat-ilink` resolves the bot token in the following order:

1. **`$WECHAT_ILINK_TOKEN`** environment variable.
2. **`token_command`** in `config.toml`: executes the configured argv directly (no shell, 30s timeout) and reads the trimmed token from `stdout`.
3. **`token_file`** in `config.toml`: reads the trimmed token from disk (defaults to `<state_dir>/bot.token`, mode `0600`).

## Configuration

All subcommands locate `config.toml` using:

1. `--config <path>` flag
2. `$WECHAT_ILINK_CONFIG` environment variable
3. `~/.config/wechat-ilink/config.toml`

See [`config.example.toml`](config.example.toml) for a complete template:

```toml
base_url = "https://ilinkai.weixin.qq.com"
bot_id = "REPLACE_WITH_BOT_ID@im.bot"
owner_id = "REPLACE_WITH_OWNER_ID@im.wechat"
state_dir = "~/.local/state/wechat-ilink"

# Optional external secret command (overrides token_file when set):
# token_command = ["secret-tool", "lookup", "service", "wechat-ilink"]
token_file = "~/.local/state/wechat-ilink/bot.token"

poll_seconds = 2
max_file_bytes = 20971520 # 20 MiB
hook_cooldown_seconds = 2

# Optional shell command run when new unread messages arrive:
on_message = ""

# Optional HTTP health endpoint (`GET /health`):
# health_listen = "127.0.0.1:18596"
```

### Configuration Fields

| Key | Default | Description |
| :--- | :--- | :--- |
| `base_url` | `https://ilinkai.weixin.qq.com` | iLink HTTPS endpoint (`*.weixin.qq.com` or `*.wechat.com` only) |
| `bot_id` | *(required)* | Bound iLink bot ID (`...@im.bot`) |
| `owner_id` | *(required)* | Authorized WeChat user ID (`...@im.wechat`); all other senders are ignored |
| `state_dir` | `~/.local/state/wechat-ilink` | Directory holding `state.db`, `delivery.lock`, `bot.token`, and `media/` |
| `token_file` | `<state_dir>/bot.token` | Path to `0600` bot token file |
| `token_command` | `[]` | External command array printing the bot token to `stdout` |
| `poll_seconds` | `2` | Retry delay in seconds after polling errors (`60s` on session expiry `ret=-14`) |
| `max_file_bytes` | `20971520` (20 MiB) | Maximum size in bytes for inbound media downloads and outbound file uploads |
| `on_message` | `""` | Optional shell command (`sh -c`, 45s timeout) run when new unread messages arrive |
| `hook_cooldown_seconds` | `2` | Minimum seconds between consecutive `on_message` executions |
| `health_listen` | `""` | Optional `host:port` serving JSON health status at `GET /health` |
| `bot_agent` | `WeChatILinkCLI/0.1.0` | Client identifier sent in `base_info.bot_agent` |

When `on_message` runs, it receives three environment variables in addition to the daemon's environment:

- `WECHAT_UNREAD_COUNT`: current unread message count in SQLite
- `WECHAT_LATEST_ID`: deduplicated local ID of the latest accepted inbound message
- `WECHAT_CONFIG`: resolved path to `config.toml`

## Running the Daemon

```bash
wechat-ilink daemon [--config <path>]
```

`wechat-ilink daemon` runs in the foreground until interrupted (`SIGINT` or `SIGTERM`), suitable for `systemd`, `launchd`, or a supervisor:

- Sends `msg/notifystart` on startup and `msg/notifystop` on shutdown.
- Long-polls `getupdates` and persists the sync cursor (`get_updates_buf`) in `<state_dir>/state.db`.
- Accepts only direct messages (`message_type = 1`, non-group) from `owner_id`.
- Stores text messages, quoted message excerpts (matched against local message history or inline reference payloads), and server-transcribed voice notes (`kind=voice`).
- Downloads and decrypts (`AES-128-ECB`) inbound images, files, and videos to `<state_dir>/media/YYYY-MM-DD/`.
- Coordinates outbound delivery with CLI subcommands via `<state_dir>/delivery.lock` (`flock`) and flushes any held messages when the owner replies.

Run only one active `daemon` instance per bot token at a time so pollers do not compete for the same `getupdates` cursor.

## Command Reference

### `read`

Read inbound messages from the local SQLite inbox. By default, `read` returns unread messages in arrival order and atomically marks them as read.

```bash
wechat-ilink read [flags]
```

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--unread` | `true` | Read only unread messages (`--unread=false` reads recent history) |
| `--recent` | `false` | Read recent message history instead of unread only |
| `--no-ack` | `false` | Do not mark returned unread messages as read |
| `--limit <n>` | `50` | Maximum number of messages to return |
| `--json` | `false` | Output a JSON array of message objects |
| `--config <path>` | default | Path to `config.toml` |

Example plain-text output:

```text
[seq=12 id=4f9a1c2e time=2026-03-25 08:15:02Z kind=file]
  > Previous message excerpt
  Please review this PDF.
  [attachment: kind=file name=spec.pdf size=184320 path=/home/user/.local/state/wechat-ilink/media/2026-03-25/8841209_0_spec.pdf]
```

### `send`

Enqueue and deliver a text message to `owner_id`. Reads from positional arguments or `stdin` when no message arguments are given (or when `--stdin` is set).

```bash
wechat-ilink send [flags] [message...]
```

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--stdin` | `false` | Force reading the message body from `stdin` |
| `--json` | `false` | Output JSON delivery receipt (`enqueued`, `delivered`, `held_by_quota`, `outbox_ids`) |
| `--config <path>` | default | Path to `config.toml` |

Messages longer than `3800` UTF-8 bytes are automatically split into multiple chunks without breaking multi-byte characters, preferring paragraph, newline, sentence, or whitespace boundaries.

### `send-file`

Encrypt (`AES-128-ECB`), upload to WeChat CDN, and send an image or file attachment up to `max_file_bytes`. Flags may appear before or after `<path>`.

```bash
wechat-ilink send-file <path> [--image] [--caption "..."] [--json] [--config <path>]
```

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--image` | `false` | Force sending as a WeChat image item (`.jpg`, `.jpeg`, `.png`, `.gif`, `.webp`, `.bmp` are auto-detected as images) |
| `--caption <text>` | `""` | Optional text message sent immediately after the file |
| `--json` | `false` | Output JSON delivery receipt |
| `--config <path>` | default | Path to `config.toml` |

### `typing`

Show or cancel the `"Typing..."` status indicator in the owner's WeChat chat header. Automatically fetches and caches `typing_ticket` via `getconfig`, refreshing once if expired.

```bash
wechat-ilink typing [--cancel] [--config <path>]
```

### `status`

Inspect local inbox/outbox counts, `context_token` readiness, proactive quota usage, last poll/inbound/delivery timestamps, and the last recorded poll error.

```bash
wechat-ilink status [--json] [--config <path>]
```

### `version`

Print the CLI version (`wechat-ilink version`, `-v`, or `--version`).

## Outbox Queue & Proactive Quota

- **Context initialization**: WeChat iLink requires a `context_token` issued by an inbound message before outbound delivery works (`Context Ready: true` in `wechat-ilink status`).
- **Proactive message limit**: iLink permits up to **9 consecutive outbound messages** after the owner's last inbound message (returning `ret = -2` once exhausted). After 9 outbound posts without an inbound reply, `wechat-ilink` uses the 10th slot to send a single reminder prompt, places remaining outbox items on hold in SQLite (`holding=true`), and automatically flushes the held queue when the owner next replies in WeChat. That wake reply unlocks delivery without being stored as an unread message or triggering `on_message`.
- **Crash safety**: Outbox rows transition from `queued` to `posting` before the HTTP call and `sent` afterward. Any row left in `posting` across an unexpected crash is marked `uncertain` on next startup so messages are not blindly double-sent.

## Agent Skill

The repository bundles a reusable agent skill at [`skills/wechat-ilink/SKILL.md`](skills/wechat-ilink/SKILL.md) for AI coding agents that support `SKILL.md` instructions.

To install the skill, copy or symlink `skills/wechat-ilink` into your agent's skills directory (for example, `.agents/skills/wechat-ilink/`):

```bash
mkdir -p .agents/skills
cp -R skills/wechat-ilink .agents/skills/wechat-ilink
```

The skill documents:

- **Channel isolation**: reply via `wechat-ilink` when woken by an inbound WeChat message without echoing responses to other channels, and push to WeChat from other sessions only when requested.
- **Standard command sequence**: `read --unread` (or `read --recent --no-ack` for context), `typing` before multi-step work, quoted heredocs with `send`, `send-file` for images/documents, and `status` when checking proactive quota holds.

## Security & Scope

- **Single-owner DM filtering**: messages where `from_user_id != owner_id`, `message_type != 1`, or `group_id != ""` are dropped before touching SQLite, disk media, or `on_message` hooks.
- **Strict HTTPS origin checks**: API and CDN requests enforce `https://` on `weixin.qq.com`, `*.weixin.qq.com`, `wechat.com`, or `*.wechat.com`, with HTTP redirects disabled.
- **Local permissions**: `state_dir` and media subdirectories are created with mode `0700`; `config.toml`, `bot.token`, `state.db`, and downloaded attachments are written with mode `0600`.
- **Disclaimer**: Independent open-source client; not an official Tencent product. Use only with accounts you are authorized to operate and in accordance with applicable terms of service.

## License

[MIT](LICENSE)
