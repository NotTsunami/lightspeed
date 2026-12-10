# Lightspeed

A low-latency, self-hosted Twitch chatbot: the chat side of StreamElements or
Streamlabs, in one Go binary you run yourself. It talks only to Twitch, with no
third-party account, cloud hop or telemetry. A separate local app edits its
config.

## Features

| Area | What it does |
|---|---|
| Loyalty | Watch-time points every interval with sub and follower multipliers, lurkers included. Pauses while offline unless `earn_while_offline` is set. The bot itself, common bots and `blocked_users` never earn. `[loyalty].enabled` switches every points command. |
| Points | `!points` (`!balance`, `!bal`), `!leaderboard` (`!top`), `!give <@user> <amount\|N%\|all>`, and mod-only `!addpoints <@user\|all> <amount>` (negative deducts). |
| Gamble | `!gamble <amount\|N%\|all>` (`!bet`) with `10k` / `4.5m` shorthand, a cooldown and an audit log. `!stats [@user]` shows the record. |
| Duel | `!duel <@user> <amount>`, answered with `!accept` or `!decline`. |
| Viewer info | `!watchtime [@user]` (live time only), `!followage [@user]`, `!uptime`. |
| Shoutouts | Mod-only `!so <@user>` (`!shoutout`), plus Twitch's shoutout card while live. Automatic raid shoutouts. |
| Custom commands | Text responses with cooldowns, a mod-only option, and `{user}` `{channel}` `{count}` placeholders. |
| Timers | Recurring messages while live. |
| Moderation | Blocked words, regex patterns and presets (`profanity`, `ascii_spam`, `caps_spam`, `repeated_chars`, `link_spam`), resistant to leetspeak and spacing tricks. Delete, timeout, or warn (once per chatter per 30 seconds). Mods and the broadcaster are exempt. |
| Event alerts | Sub, resub, gift sub, follow and raid messages; blank one to silence it. |
| Stimulus redeem | A channel-point reward that grants points to everyone in chat. The bot marks it fulfilled, or refunds it if the grant fails. |
| Fun | `!8ball <question>`. |

Turn off any single command by listing it in `[commands].disabled`. `!commands`
lists what is available.

## How it works

- One EventSub WebSocket carries chat and every event; replies go out through
  Helix Send Chat Message. Redelivered events are dropped by message ID.
- Viewer state lives in memory and is flushed to SQLite (WAL) every 2 seconds in
  one transaction. The SQLite driver is pure Go, so no C toolchain is needed.
- Helix calls and moderation run off the message pipeline.
- Outbound chat stays under Twitch's 100 messages per 30 seconds. Lines over
  budget wait in a 256-line queue, and are dropped once it is full.

## Security

- **No client secret.** The Twitch app is registered as Public.
- **Encrypted tokens.** Token caches are encrypted with DPAPI on Windows
  (plaintext, mode 0600, elsewhere). An unreadable cache just means logging in
  again.
- **Local-only config editor.** It listens on loopback, accepts only local
  connections with a local `Host` header (blocking DNS rebinding), and rejects
  cross-site requests.
- **Safe moderation config.** A timeout must be 1 second to 14 days (Helix
  treats 0 as a permanent ban), and regex patterns must compile.
- **Small surface.** A hand-rolled Helix client, pure-Go SQLite, and every
  network call goes to Twitch.

## Setup

Requires Go 1.27.4 or newer.

1. Create an app at <https://dev.twitch.tv/console/apps> with **Client Type:
   Public** (the redirect URL can be `http://localhost`).
2. Build both programs: `go build -o bin/ ./cmd/...`
3. Configure: copy `config.example.toml` to `config.toml` and set `username`,
   `channel` and `client_id`, or run `./bin/lightspeed-config` to edit it in your
   browser (`127.0.0.1:8077`).
4. Log in: `./bin/lightspeed --auth`, then open the printed URL on any device.
   If the bot uses its own account, also run `./bin/lightspeed --auth-broadcaster`
   while logged in as the channel owner, for subscriber events and the stimulus
   redeem. Everything else works without it.
5. Make the bot a moderator in your channel, then run `./bin/lightspeed`.

Tokens refresh on their own; a bot left unused for over 30 days needs `--auth`
again. The config editor rewrites `config.toml` without its comments, and
timers, event messages and the stimulus redeem are edited in the file directly.
Restart the bot to apply changes.

## Layout

```
cmd/lightspeed/         the bot
cmd/lightspeed-config/  the config editor
internal/auth/          device-code login, token refresh, encrypted cache
internal/bot/           chat pipeline, commands, moderation, timers, events
internal/config/        TOML config, validation, command registry
internal/eventsub/      EventSub WebSocket client
internal/filters/       moderation rules and normalization
internal/helix/         minimal Helix API client
internal/logging/       zap setup for both programs
internal/loyalty/       watch-time awards and wagers
internal/store/         in-memory state backed by SQLite
internal/webui/         config editor server and page
```

## Test

```sh
go test ./...
```
