# Lightspeed

[![CI](https://github.com/NotTsunami/lightspeed/actions/workflows/ci.yml/badge.svg)](https://github.com/NotTsunami/lightspeed/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/NotTsunami/lightspeed)](https://github.com/NotTsunami/lightspeed/releases/latest)

A self-hosted Twitch chatbot: loyalty points, games, moderation, timers and
alerts in one Go binary. It covers the chat side of StreamElements or
Streamlabs, runs on your own machine, and talks only to Twitch.

## Features

| Area | What it does |
|---|---|
| Loyalty | Points for watch time, with subscriber and follower multipliers. Lurkers earn too. |
| Games | `!gamble`, `!duel` and `!8ball`, with cooldowns and wager limits. |
| Moderation | Blocked words, regex patterns, and presets for profanity, caps, symbols, repeated characters and links. Deletes, times out or warns. |
| Commands | Text commands with cooldowns and `{user}` `{channel}` `{count}` placeholders, set in the config or added from chat. |
| Timers | Recurring messages while live, posted only when chat is active. |
| Alerts | Subs, resubs, gift subs, follows and raids, with automatic raid shoutouts. |

## Commands

| Command | Who | What it does |
|---|---|---|
| `!points` (`!balance`, `!bal`) | Everyone | Show your balance. |
| `!leaderboard` (`!top`) | Everyone | Show the top five. |
| `!give <@user> <amount>` (`!tip`) | Everyone | Give points to another chatter. |
| `!gamble <amount>` (`!bet`) | Everyone | Wager points on a coin flip. |
| `!stats [@user]` | Everyone | Show a gamble record. |
| `!duel <@user> <amount>` | Everyone | Challenge a chatter, who answers with `!accept` or `!decline`. |
| `!watchtime [@user]`, `!followage [@user]`, `!uptime` | Everyone | Viewer and stream info. |
| `!8ball <question>` | Everyone | Ask the magic 8-ball. |
| `!commands [custom] [page]` (`!help`) | Everyone | List the built-in commands, or with `custom` the text commands. Mods also see the mod-only ones. |
| `!addpoints <@user\|all> <amount>` | Mods | Add points, or deduct with a negative amount. |
| `!so <@user>` (`!shoutout`) | Mods | Shout out another streamer. |
| `!permit <@user>` | Mods | Let a viewer post links for a minute. |
| `!command add\|edit\|remove <name> [response]` (`!cmd`) | Mods | Manage text commands from chat. |
| `!gamblewinrate [rate]` (`!winrate`) | Mods | Show the gamble win chance, or set it (`0.45` or `45%`). |

Amounts can be written as `500`, `10k`, `4.5m`, `50%` or `all`. Any command
can be turned off in `[commands].disabled`.

## Setup

1. Download the archive for your platform from
   [Releases](https://github.com/NotTsunami/lightspeed/releases/latest), or
   build from source with Go 1.27.5 or newer: `go build -o bin/ ./cmd/...`
2. Create an app at <https://dev.twitch.tv/console/apps> with Client Type
   **Public**. The redirect URL can be `http://localhost`.
3. Copy `config.example.toml` to `config.toml` and set `channel` and
   `client_id`. Or run `lightspeed-config` to edit the config in your browser.
4. Run `lightspeed --auth` and open the link it prints. The bot chats as
   whichever Twitch account approves it, so log in to Twitch as the bot's
   account first (or as yourself, to run it on your own account).
5. Make the bot a moderator in your channel, then run `lightspeed`.

Restart the bot to apply config changes. Tokens refresh on their own. If
Twitch rejects the saved login (it was revoked, or sat unused for over 30
days), the bot stops and asks you to run `--auth` again.

## Moderation

Filters do nothing until you add words, patterns or presets under `[filters]`.
Blocked words match whole words: `ass` leaves "class" alone, and `scam*` also
matches "scammer". Matching sees through leetspeak, spacing and stretched
letters. Twitch's own emotes don't count as caps or symbols.

The broadcaster, moderators and VIPs are exempt from the filters and from
command cooldowns.

## How it works

- Chat and events arrive over one EventSub WebSocket. Replies go out through
  the Helix chat API.
- Outbound chat stays inside Twitch's limits: 100 messages per 30 seconds as
  the broadcaster, a moderator or a VIP, and otherwise 20 per 30 seconds and
  one per second.
- Viewer data is held in memory and saved to SQLite every two seconds. The
  SQLite driver is pure Go, so builds need no C toolchain.
- During a shared-chat session the bot stays quiet unless
  `ignore_shared_chat` is set to `false`.

## Security

- The Twitch app is a public client, so there is no client secret to leak.
- Tokens are encrypted with DPAPI on Windows and stored with mode 0600
  elsewhere. They are validated with Twitch at startup and every hour.
- The bot uses one login with only the scopes its features need.
- A command argument is repeated in chat only if it is a valid username or
  command name. Text added with `!command` can't start with `/`, `.` or the
  command prefix.
- The config editor listens on loopback only, checks the `Host` header and
  rejects cross-site requests.

## Chat Bot badge

Lightspeed's messages don't show Twitch's Chat Bot badge, and the bot isn't
listed under Chat Bots in the viewer list. Twitch gives both only to bots that
send with an app access token, which requires a client secret. Lightspeed uses
a public client and a user token so there is no secret to keep on your
machine. Nothing else about the bot is affected.

## Development

```sh
go test ./...
scripts/package.sh v0.0.0   # build the release archives into dist/
```

Lightspeed is not affiliated with Twitch. Released under the
[MIT License](LICENSE).
