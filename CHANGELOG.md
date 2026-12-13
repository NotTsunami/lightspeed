# Changelog

## v1.2.2 (2026-12-13)

### Changed

- `!commands` answers in one message. It lists the built-in commands, and
  `!commands custom` lists the text commands; a long list is split into pages
  (`!commands custom 2`). Mod-only commands are listed only to mods. Each list
  is answered at most once every 30 seconds, except to mods and VIPs.

### Fixed

- With `ignore_shared_chat`, the bot is now silent for the whole session:
  timers, alerts and raid shoutouts were still being posted to every channel
  in it. Follows and subs are still recorded.
- The link filter catches bare domains under any top-level domain, such as
  `example.ru` or `free.shop`, instead of 16 common ones. Words that happen to
  end in one, like `readme.md` or `hello.world`, now count as links too;
  `!permit` lets a viewer past.
- A blank `database.path` or `auth.token_path` now uses the default file. A
  blank database path used to give a temporary database that lost every point
  on restart.

## v1.2.1 (2026-12-13)

### Changed

- A win rate set with `!gamblewinrate` is saved and survives a restart. It
  stays in force until `gamble.win_chance` is edited, which replaces it:
  whichever was changed last applies.
- The database moves to schema version 3 on first start. v1.2.0 will not open
  it afterwards.

## v1.2.0 (2026-12-12)

### Upgrading

- Rename `filters.profanity_action` to `filters.action` in your config. The old
  key is no longer read, and the default (`delete`) applies without it.
- Remove `[stimulus]` and `auth.broadcaster_token_path` from your config, and
  delete the stimulus reward from your channel's Channel Points settings: the
  bot no longer fulfils it. `tokens.broadcaster.json` can be deleted.
- Timers need `interval_seconds` of at least 60.
- `ignore_shared_chat` now defaults to `true`.

### Added

- `!permit <@user>` (mods): lets a viewer past the link filter for
  `filters.permit_seconds` (60 by default).
- `!command add|edit|remove <name> [response]` (mods, alias `!cmd`): manage
  text commands from chat. They are kept in the database and take effect at
  once. Built-in and config-file commands can't be replaced from chat, and a
  response can't start with `/`, `.` or the command prefix.
- `!gamblewinrate [rate]` (mods, alias `!winrate`): show the gamble win
  chance, or set it with a number from 0 to 1 or a percentage. The change
  lasts until the bot restarts.
- VIPs are exempt from the chat filters and command cooldowns, as moderators
  are.
- Timers take `min_chat_lines`, and post only when chat has moved since their
  last post. Timers sharing an interval are spread across it.
- `--version`, and release archives for Linux, macOS and Windows on amd64 and
  arm64.
- The log names any config setting this version doesn't read.

### Changed

- Shared chat is ignored by default. The bot's replies would otherwise reach
  every channel in the session.
- `filters.profanity_action` is now `filters.action`; it always applied to
  every rule.
- Warnings name the rule that was broken instead of always saying "watch your
  language".
- Twitch's emotes, cheermotes and mentions don't count toward `caps_spam` or
  `ascii_spam`.
- An open duel challenge can't be replaced by another chatter's.
- Points settings that misbehaved are rejected at startup: negative points
  per interval, non-positive multipliers, negative cooldowns or wagers, and a
  max wager below the minimum.
- The database moves to schema version 2 on first start. Databases from
  before v1.0.0 are no longer upgraded.

### Removed

- The stimulus redeem, `--auth-broadcaster` and the channel owner's token.
  Twitch's Channel Points policy restricts trading points for other
  currencies and redemptions that amount to gambling, and the redeem fed
  points into `!gamble`.

### Fixed

- Chat going out faster than Twitch allows. A bot that isn't a moderator or
  VIP is limited to one message per second, and the 30-second budget could be
  spent twice over in a burst.
- Points disappearing from a `!give` or duel when the recipient's record
  couldn't be read.
- A timeout's reason showing the chatter the pattern they matched.
- A spam wave starting one moderation call per message, and timing the same
  chatter out repeatedly.
- Commands still writing to the database while it was being closed at
  shutdown.
- A database path containing `#`, `?` or `%` failing to open.

## v1.1.1 (2026-12-10)

### Changed

- `repeated_chars` takes a run of 20 identical characters, up from 10.

### Fixed

- Chat going out faster than Twitch allows when the bot isn't a moderator. The
  bot reads its standing from the badges on its own messages: up to 100
  messages per 30 seconds as the broadcaster, a moderator or a VIP, and 20
  otherwise.
- `ascii_spam` missing art drawn with box-drawing, block, geometric-shape or
  Braille characters.

## v1.1.0 (2026-12-10)

### Added

- `*` in a blocked word matches inside longer words (`scam*` blocks "scammer").
- Tokens are validated with Twitch at startup and hourly.
- The database carries a schema version and is upgraded in place.
- A lock file stops a second bot from running on the same database.

### Changed

- The bot chats as whichever account approved `--auth`. `twitch.username` and
  `auth.scopes` are removed; configs that still have them load fine.
- Subs, resubs and gifts are read from chat notices. The broadcaster token is
  only needed for the stimulus redeem.
- Blocked words match whole words instead of any part of a word.
- Subscriber status follows the chat badge.
- Each follower is thanked once, and at most five follows a minute are
  announced.
- A login Twitch rejects stops the bot, or the stimulus redeem, instead of
  retrying forever.
- `--auth-broadcaster` only accepts the channel owner's account.
- `loyalty.interval_seconds` must be above 0.
- `!stats` reads running totals; the per-bet log is gone.
- Usernames in replies are masked with asterisks only.

### Fixed

- Filters blocking innocent messages: "class", "but", "shiitake", "lol...gg",
  rows of one emote.
- Lead moderators being treated as viewers.
- Commands repeating arbitrary text into chat.
- A failed EventSub subscription leaving the bot deaf to chat.
- Sub alerts missing when the bot runs on the channel owner's account.
- The channel owner's commands being ignored on their own account.
- The config editor overwriting a config that failed to parse, and resetting
  `broadcaster_token_path` on save.
- The config editor briefly listening on every interface when given a
  non-loopback address.
- Token cache and config files being left truncated by a crash mid-write.

### Performance

- Filter checks are about twice as fast.

## v1.0.0 (2026-12-10)

Initial release.
