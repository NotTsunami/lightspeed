# Changelog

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
