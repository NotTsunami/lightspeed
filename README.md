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
| Gamble | `!gamble <amount\|N%\|all>` (`!bet`) with `10k` / `4.5m` shorthand, and a cooldown. `!stats [@user]` shows the record: bets, wins, net, best win, worst loss and streak. |
| Duel | `!duel <@user> <amount>`, answered with `!accept` or `!decline`. |
| Viewer info | `!watchtime [@user]` (live time only), `!followage [@user]`, `!uptime`. |
| Shoutouts | Mod-only `!so <@user>` (`!shoutout`), plus Twitch's shoutout card while live. Automatic raid shoutouts. |
| Custom commands | Text responses with cooldowns, a mod-only option, and `{user}` `{channel}` `{count}` placeholders. |
| Timers | Recurring messages while live. |
| Moderation | Blocked words, regex patterns and presets (`profanity`, `ascii_spam`, `caps_spam`, `repeated_chars`, `link_spam`). Words match whole words (`ass` leaves "class" alone; `scam*` also blocks "scammer") and see through leetspeak, spacing and stretched letters. Delete, timeout, or warn (once per chatter per 30 seconds). Mods, lead mods and the broadcaster are exempt. |
| Event alerts | Sub, resub, gift sub, follow and raid messages; blank one to silence it. Each follower is thanked once, and at most five follows a minute are announced. |
| Stimulus redeem | A channel-point reward that grants points to everyone in chat. The bot marks it fulfilled, or refunds it if the grant fails. |
| Fun | `!8ball <question>`. |

Turn off any single command by listing it in `[commands].disabled`. `!commands`
lists what is available.

## How it works

- One EventSub WebSocket carries chat and every event, including the sub and
  gift notices Twitch posts in chat; replies go out through Helix Send Chat
  Message. Redelivered events are dropped by message ID, and a subscription
  that fails to register is retried.
- Viewer state lives in memory and is flushed to SQLite (WAL) every 2 seconds in
  one transaction. The SQLite driver is pure Go, so no C toolchain is needed.
  The database carries a schema version and is upgraded in place.
- A lock file next to the database keeps a second copy of the bot from running
  against it.
- Helix calls and moderation run off the message pipeline.
- Outbound chat stays under Twitch's limits: 100 messages per 30 seconds while
  the bot is the broadcaster, a moderator or a VIP (read from the badges on its
  own messages), and 20 otherwise. Lines over budget wait in a 256-line queue,
  and are dropped once it is full.

## Security

- **No client secret.** The Twitch app is registered as Public.
- **Encrypted tokens.** Token caches are encrypted with DPAPI on Windows
  (plaintext, mode 0600, elsewhere). An unreadable cache just means logging in
  again. Tokens are validated with Twitch at startup and hourly.
- **Least privilege.** The bot's own login covers everything except the
  stimulus redeem, the one feature that needs the channel owner's token.
- **No echo.** A command argument that can't be a Twitch username is never
  repeated back into chat.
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
3. Configure: copy `config.example.toml` to `config.toml` and set `channel` and
   `client_id`, or run `./bin/lightspeed-config` to edit it in your browser
   (`127.0.0.1:8077`).
4. Log in: `./bin/lightspeed --auth`, then open the printed URL on any device.
   The bot chats as whichever Twitch account approves it, so log in to Twitch
   as the bot's account first (or as yourself, to run it on your own account).
   The stimulus redeem also needs `./bin/lightspeed --auth-broadcaster`,
   approved by the channel owner. Everything else works without it.
5. Make the bot a moderator in your channel (not needed on your own account),
   then run `./bin/lightspeed`.

Tokens refresh on their own. If Twitch rejects the saved login (it was revoked,
or the bot sat unused for over 30 days), the bot stops and asks for `--auth`
again. The config editor rewrites `config.toml` without its comments, and
timers, event messages and the stimulus redeem are edited in the file directly.
Restart the bot to apply changes.

## Layout

```
cmd/lightspeed/         the bot
cmd/lightspeed-config/  the config editor
internal/auth/          device-code login, token refresh and validation, encrypted cache
internal/bot/           chat pipeline, commands, moderation, timers, events
internal/config/        TOML config, validation, command registry
internal/eventsub/      EventSub WebSocket client
internal/filters/       moderation rules and normalization
internal/fsutil/        atomic file writes and the instance lock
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
