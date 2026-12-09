---
name: wechat-ilink
description: Read and send personal WeChat messages, voice transcripts, images, and file attachments through the local `wechat-ilink` CLI. Use whenever woken by an inbound WeChat notification, asked to check WeChat messages, or asked to deliver a reply, report, image, or file to the owner's personal WeChat.
---

# WeChat iLink CLI (`wechat-ilink`)

`wechat-ilink` connects an AI agent to a single owner's personal WeChat via the WeChat iLink Bot HTTPS API (`ilinkai.weixin.qq.com`), storing inbound messages, server-transcribed voice notes, quote-replies, and AES-128-ECB decrypted attachments in a local SQLite state directory.

## Channel Isolation Rule

- **Reply in the channel where the user spoke.**
  - When woken by an inbound WeChat hook or notification, run `wechat-ilink read --unread` first and send your reply **exclusively via `wechat-ilink send` / `wechat-ilink send-file`**. Do **not** echo or duplicate the WeChat reply into other chat channels or surfaces unless explicitly asked.
  - When the user messages you in another channel, reply there and only send to WeChat when explicitly requested or when a scheduled reminder targets WeChat.

## Standard Workflow

1. **Read pending messages** (atomically marks unread messages as read):
   ```bash
   wechat-ilink read --unread
   ```
   - Use `wechat-ilink read --recent --limit 20 --no-ack` if you need recent conversation context without changing unread state.
   - Inbound voice messages arrive pre-transcribed as text (`kind=voice`).
   - Inbound images, files, and videos are pre-decrypted to local disk (`[attachment: kind=... path=/abs/path]`).

2. **Signal typing before multi-step work**:
   If fulfilling the message will take more than a couple of seconds (running commands, web search, reading files), light up WeChat's `"Typing..."` header first:
   ```bash
   wechat-ilink typing
   ```

3. **Send a text reply** (always prefer a quoted heredoc over command-line arguments so quotes, `$vars`, backticks, and newlines are preserved):
   ```bash
   wechat-ilink send <<'WXMSG'
   Concise plain-text reply for mobile WeChat reading.
   WXMSG
   ```
   Long replies are automatically split at UTF-8 sentence/paragraph boundaries (`<= 3800` bytes per message).

4. **Send an image or file attachment**:
   ```bash
   wechat-ilink send-file /path/to/chart.png
   wechat-ilink send-file /path/to/report.pdf --caption "Here is the PDF report."
   ```

5. **Inspect connection and proactive quota**:
   ```bash
   wechat-ilink status
   ```
   WeChat iLink allows up to **9 proactive outbound messages** after the owner's last inbound message. If `status` or `send` reports `queued_by_quota > 0`, `wechat-ilink` has already sent a one-line wake prompt and safely queued your message in SQLite; do **not** retry in a loop—the daemon delivers it automatically as soon as the owner replies in WeChat.
