// Package config loads and validates the bot's TOML configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/NotTsunami/lightspeed/internal/fsutil"
)

// Config is the full runtime configuration.
type Config struct {
	Twitch   TwitchConfig   `toml:"twitch"`
	Auth     AuthConfig     `toml:"auth"`
	Database DatabaseConfig `toml:"database"`
	Commands CommandsConfig `toml:"commands"`
	Loyalty  LoyaltyConfig  `toml:"loyalty"`
	Gamble   GambleConfig   `toml:"gamble"`
	Duel     DuelConfig     `toml:"duel"`
	Fun      FunConfig      `toml:"fun"`
	Filters  FiltersConfig  `toml:"filters"`
	Events   EventsConfig   `toml:"events"`
	Stimulus StimulusConfig `toml:"stimulus"`
	Shoutout ShoutoutConfig `toml:"shoutout"`
	Timers   []TimerConfig  `toml:"timers"`
}

// ShoutoutConfig controls !so and automatic raid shoutouts. Message
// placeholders: {user} {login} {game} {title} {channel}.
type ShoutoutConfig struct {
	Enabled bool   `toml:"enabled"`
	Message string `toml:"message"`
	// Native also fires Twitch's shoutout card (mod only, live only, rate-limited).
	Native bool `toml:"native"`
	// AutoOnRaid shouts out raids of at least MinRaidViewers viewers.
	AutoOnRaid     bool `toml:"auto_on_raid"`
	MinRaidViewers int  `toml:"min_raid_viewers"`
}

// StimulusConfig controls the channel-point redeem that grants Points to
// everyone in chat. The bot creates the reward under its own Client ID so it
// can fulfill or cancel redemptions. Message placeholders: {user} {points}
// {channel}.
type StimulusConfig struct {
	Enabled bool `toml:"enabled"`
	// RewardTitle identifies the reward across restarts; changing it creates a
	// new reward.
	RewardTitle string `toml:"reward_title"`
	Prompt      string `toml:"prompt"`
	// Cost applies only when the reward is first created.
	Cost    int    `toml:"cost"`
	Points  int64  `toml:"points"`
	Message string `toml:"message"`
}

// FunConfig controls !8ball.
type FunConfig struct {
	Enabled bool `toml:"enabled"`
	// EightBallResponses falls back to DefaultEightBallResponses when empty.
	EightBallResponses []string `toml:"eightball_responses"`
}

// DefaultEightBallResponses are the classic magic 8-ball answers.
var DefaultEightBallResponses = []string{
	"It is certain.",
	"It is decidedly so.",
	"Without a doubt.",
	"Yes. Definitely.",
	"You may rely on it.",
	"As I see it, yes.",
	"Most likely.",
	"Outlook good.",
	"Signs point to yes.",
	"Reply hazy, try again.",
	"Ask again later.",
	"Better not tell you now.",
	"Cannot predict now.",
	"Concentrate and ask again.",
	"Don't count on it.",
	"My reply is no.",
	"My sources say no.",
	"Outlook not so good.",
	"Very doubtful.",
}

// EventsConfig holds the chat announcements for EventSub events. A blank
// message silences that one event. Placeholders:
//
//	sub      {user} {channel}
//	resub    {user} {channel} {months}
//	giftsub  {user} {channel} {count}
//	follow   {user} {channel}
//	raid     {user} {channel} {viewers}
type EventsConfig struct {
	Enabled        bool   `toml:"enabled"`
	SubMessage     string `toml:"sub_message"`
	ResubMessage   string `toml:"resub_message"`
	GiftSubMessage string `toml:"giftsub_message"`
	FollowMessage  string `toml:"follow_message"`
	RaidMessage    string `toml:"raid_message"`
}

// AuthConfig configures the device-code login for a Public Twitch app. The bot
// chats as whichever account approved `lightspeed --auth`.
type AuthConfig struct {
	ClientID  string `toml:"client_id"`
	TokenPath string `toml:"token_path"`
	// BroadcasterTokenPath holds the channel owner's token, which only the
	// stimulus reward needs (`lightspeed --auth-broadcaster`).
	BroadcasterTokenPath string `toml:"broadcaster_token_path"`
}

// TwitchConfig names the channel the bot runs in.
type TwitchConfig struct {
	Channel string `toml:"channel"`
	// IgnoreSharedChat skips moderation and commands during a shared-chat
	// session; your own viewers still earn watch time.
	IgnoreSharedChat bool `toml:"ignore_shared_chat"`
}

// DatabaseConfig controls local storage.
type DatabaseConfig struct {
	Path string `toml:"path"`
}

// CommandsConfig controls command parsing, custom commands, and which
// built-ins are off.
type CommandsConfig struct {
	Prefix string          `toml:"prefix"`
	Custom []CustomCommand `toml:"custom"`
	// Disabled holds canonical built-in names; disabling one disables its aliases.
	Disabled []string `toml:"disabled"`
}

// BuiltinCommand is one built-in chat command. Name is canonical and is the
// key in CommandsConfig.Disabled. The bot package maps each Name to a handler,
// and the config UI reads this list from the server.
type BuiltinCommand struct {
	Name        string   `json:"name"`
	Aliases     []string `json:"aliases"`
	Description string   `json:"description"`
}

// BuiltinCommands are the bot's built-in commands, in UI display order.
var BuiltinCommands = []BuiltinCommand{
	{"ping", nil, "Health check. Replies “pong! ⚡”."},
	{"points", []string{"balance", "bal"}, "Show your loyalty point balance."},
	{"gamble", []string{"bet"}, "Wager loyalty points on a coin flip."},
	{"duel", nil, "Challenge another chatter to a coin-flip duel."},
	{"accept", nil, "Accept a pending duel challenge."},
	{"decline", nil, "Decline a pending duel challenge."},
	{"leaderboard", []string{"top"}, "Show the top point holders."},
	{"give", []string{"tip"}, "Give some of your points to another chatter."},
	{"addpoints", nil, "Mod-only: grant or deduct points for one viewer or everyone in chat."},
	{"uptime", nil, "Show how long the stream has been live."},
	{"followage", nil, "Show how long you (or another user) have followed the channel."},
	{"watchtime", nil, "Show how long you (or another chatter) have watched the stream."},
	{"commands", []string{"help"}, "List the available commands."},
	{"8ball", []string{"eightball"}, "Fun: ask the magic 8-ball a yes/no question."},
	{"stats", []string{"gamblestats"}, "Show your (or another chatter's) gamble record."},
	{"so", []string{"shoutout"}, "Mod-only: shout out another streamer."},
}

// canonicalCommand maps every built-in name and alias to its canonical name.
var canonicalCommand = func() map[string]string {
	m := make(map[string]string, len(BuiltinCommands)*2)
	for _, bc := range BuiltinCommands {
		m[bc.Name] = bc.Name
		for _, a := range bc.Aliases {
			m[a] = bc.Name
		}
	}
	return m
}()

// CommandEnabled reports whether the built-in invoked as name is enabled.
// Names that aren't built-ins (custom commands) are always enabled.
func (c *Config) CommandEnabled(name string) bool {
	canon, ok := CanonicalCommand(name)
	if !ok {
		return true
	}
	return !slices.Contains(c.Commands.Disabled, canon)
}

// CanonicalCommand resolves a built-in name or alias; ok is false otherwise.
func CanonicalCommand(name string) (canon string, ok bool) {
	canon, ok = canonicalCommand[name]
	return canon, ok
}

// CustomCommand is a text command. Response placeholders: {user} {channel}
// {count} (a persistent per-command counter).
type CustomCommand struct {
	Name            string `toml:"name"` // without the prefix
	Response        string `toml:"response"`
	CooldownSeconds int    `toml:"cooldown_seconds"` // global; 0 means none
	ModOnly         bool   `toml:"mod_only"`
}

// TimerConfig is a message posted on a fixed interval while live.
type TimerConfig struct {
	Name            string `toml:"name"`
	IntervalSeconds int    `toml:"interval_seconds"`
	Message         string `toml:"message"`
}

// LoyaltyConfig controls the loyalty module: the points economy and the
// games that wager it (tuned in GambleConfig and DuelConfig). Enabled switches
// all of it.
type LoyaltyConfig struct {
	Enabled            bool     `toml:"enabled"`
	IntervalSeconds    int      `toml:"interval_seconds"`
	PointsPerInterval  int64    `toml:"points_per_interval"`
	SubMultiplier      float64  `toml:"sub_multiplier"`
	FollowerMultiplier float64  `toml:"follower_multiplier"`
	CurrencyName       string   `toml:"currency_name"`
	BlockedUsers       []string `toml:"blocked_users"` // logins that never earn or receive points
	EarnWhileOffline   bool     `toml:"earn_while_offline"`
}

// GambleConfig tunes !gamble. Message placeholders: {user} {amount} {wager}
// {balance} {currency}; a blank message uses the default.
type GambleConfig struct {
	WinChance        float64 `toml:"win_chance"`
	PayoutMultiplier float64 `toml:"payout_multiplier"`
	CooldownSeconds  int     `toml:"cooldown_seconds"`
	MinWager         int64   `toml:"min_wager"`
	MaxWager         int64   `toml:"max_wager"` // 0 means no cap
	WinMessage       string  `toml:"win_message"`
	LoseMessage      string  `toml:"lose_message"`
}

// DuelConfig tunes !duel. WinMessage placeholders: {winner} {loser} {amount}
// {currency}; a blank message uses the default.
type DuelConfig struct {
	CooldownSeconds int    `toml:"cooldown_seconds"`
	MinWager        int64  `toml:"min_wager"`
	MaxWager        int64  `toml:"max_wager"`      // 0 means no cap
	AcceptSeconds   int    `toml:"accept_seconds"` // how long a challenge stays open
	WinMessage      string `toml:"win_message"`
}

// Default chat messages, also used when a game or stimulus message is blank.
const (
	DefaultGambleWinMessage  = "🎉 you won {amount} {currency}! balance: {balance}."
	DefaultGambleLoseMessage = "💀 you lost {amount} {currency}. balance: {balance}."
	DefaultDuelWinMessage    = "🪙 the coin flips… @{winner} beats @{loser} and takes {amount} {currency}! 🏆"

	DefaultStimulusMessage = "Stimmy applied HOLD, thank @{user}"

	DefaultSubMessage     = "🎉 thanks for subscribing, @{user}! welcome aboard."
	DefaultResubMessage   = "🎉 @{user} resubscribed for {months} months. Thank you!"
	DefaultGiftSubMessage = "🎁 @{user} gifted {count} sub(s)! 💜"
	DefaultFollowMessage  = "💜 thanks for the follow, @{user}!"
	DefaultRaidMessage    = "🚀 @{user} raided with {viewers} viewer(s). Welcome, raiders!"

	DefaultShoutoutMessage = "📣 go show some love to {user} at https://twitch.tv/{login}. They were last streaming {game}!"
)

// FiltersConfig controls chat moderation. Presets share ProfanityAction.
type FiltersConfig struct {
	Enabled         bool     `toml:"enabled"`
	ProfanityAction string   `toml:"profanity_action"` // delete|timeout|warn
	TimeoutSeconds  int      `toml:"timeout_seconds"`
	BlockedWords    []string `toml:"blocked_words"`
	BlockedPatterns []string `toml:"blocked_patterns"` // regexps on the raw message
	Presets         []string `toml:"presets"`          // names from FilterPresets
}

// FilterPreset names a built-in rule bundle implemented in package filters.
type FilterPreset struct {
	Name        string
	Description string
}

// FilterPresets are the built-in presets, in UI display order. A filters test
// checks each has an implementation.
var FilterPresets = []FilterPreset{
	{"profanity", "Block a built-in list of common profanity (evasion-resistant)."},
	{"ascii_spam", "Block messages that are mostly symbols / ASCII art."},
	{"caps_spam", "Block messages that are mostly capital letters (shouting)."},
	{"repeated_chars", "Block long runs of one repeated character (floods)."},
	{"link_spam", "Block messages containing URLs."},
}

func isFilterPreset(name string) bool {
	for _, p := range FilterPresets {
		if p.Name == name {
			return true
		}
	}
	return false
}

// Load reads, normalizes, and validates a config file.
func Load(path string) (*Config, error) {
	var c Config
	c.applyDefaults()

	if _, err := toml.DecodeFile(path, &c); err != nil {
		return nil, fmt.Errorf("decode config %q: %w", path, err)
	}

	c.Normalize()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	c.Database.Path = "lightspeed.db"
	c.Commands.Prefix = "!"
	c.Auth.TokenPath = "tokens.json"
	c.Auth.BroadcasterTokenPath = "tokens.broadcaster.json"

	c.Loyalty = LoyaltyConfig{
		Enabled:            true,
		IntervalSeconds:    300,
		PointsPerInterval:  10,
		SubMultiplier:      2.0,
		FollowerMultiplier: 1.5,
		CurrencyName:       "points",
	}
	c.Gamble = GambleConfig{
		WinChance:        0.5,
		PayoutMultiplier: 2.0,
		CooldownSeconds:  10,
		MinWager:         1,
		MaxWager:         0,
		WinMessage:       DefaultGambleWinMessage,
		LoseMessage:      DefaultGambleLoseMessage,
	}
	c.Duel = DuelConfig{
		CooldownSeconds: 30,
		MinWager:        1,
		MaxWager:        0,
		AcceptSeconds:   60,
		WinMessage:      DefaultDuelWinMessage,
	}
	c.Fun = FunConfig{
		Enabled:            true,
		EightBallResponses: DefaultEightBallResponses,
	}
	c.Filters = FiltersConfig{
		Enabled:         true,
		ProfanityAction: "delete",
		TimeoutSeconds:  600,
	}
	c.Events = EventsConfig{
		Enabled:        true,
		SubMessage:     DefaultSubMessage,
		ResubMessage:   DefaultResubMessage,
		GiftSubMessage: DefaultGiftSubMessage,
		FollowMessage:  DefaultFollowMessage,
		RaidMessage:    DefaultRaidMessage,
	}
	c.Shoutout = ShoutoutConfig{
		Enabled:        true,
		Message:        DefaultShoutoutMessage,
		Native:         true,
		AutoOnRaid:     true,
		MinRaidViewers: 1,
	}
	c.Stimulus = StimulusConfig{
		Enabled:     false,
		RewardTitle: "Stimmy",
		Prompt:      "Drop a stimulus: grant points to everyone watching right now.",
		Cost:        1500,
		Points:      150000,
		Message:     DefaultStimulusMessage,
	}
}

// Normalize canonicalizes user-entered fields: trims and lowercases names,
// strips control characters from chat text (they could inject extra lines),
// and fills blank messages with defaults.
func (c *Config) Normalize() {
	c.Twitch.Channel = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(c.Twitch.Channel, "#")))
	c.Auth.ClientID = strings.TrimSpace(c.Auth.ClientID)
	c.Commands.Prefix = strings.TrimSpace(c.Commands.Prefix)
	if c.Commands.Prefix == "" {
		c.Commands.Prefix = "!"
	}
	if c.Auth.TokenPath == "" {
		c.Auth.TokenPath = "tokens.json"
	}
	if c.Auth.BroadcasterTokenPath == "" {
		c.Auth.BroadcasterTokenPath = "tokens.broadcaster.json"
	}
	// Custom command names: lowercase, no prefix, first word only.
	for i := range c.Commands.Custom {
		name := strings.ToLower(strings.TrimSpace(StripControl(c.Commands.Custom[i].Name)))
		name = strings.TrimPrefix(name, c.Commands.Prefix)
		if fields := strings.Fields(name); len(fields) > 0 {
			name = fields[0]
		}
		c.Commands.Custom[i].Name = name
		c.Commands.Custom[i].Response = strings.TrimSpace(StripControl(c.Commands.Custom[i].Response))
	}
	c.Gamble.WinMessage = messageOrDefault(c.Gamble.WinMessage, DefaultGambleWinMessage)
	c.Gamble.LoseMessage = messageOrDefault(c.Gamble.LoseMessage, DefaultGambleLoseMessage)
	c.Duel.WinMessage = messageOrDefault(c.Duel.WinMessage, DefaultDuelWinMessage)

	// Event messages stay blank when blank: that silences the event.
	c.Events.SubMessage = strings.TrimSpace(StripControl(c.Events.SubMessage))
	c.Events.ResubMessage = strings.TrimSpace(StripControl(c.Events.ResubMessage))
	c.Events.GiftSubMessage = strings.TrimSpace(StripControl(c.Events.GiftSubMessage))
	c.Events.FollowMessage = strings.TrimSpace(StripControl(c.Events.FollowMessage))
	c.Events.RaidMessage = strings.TrimSpace(StripControl(c.Events.RaidMessage))

	// Timers post on their own, so they are cleaned like the other chat text.
	for i := range c.Timers {
		c.Timers[i].Name = strings.TrimSpace(StripControl(c.Timers[i].Name))
		c.Timers[i].Message = strings.TrimSpace(StripControl(c.Timers[i].Message))
	}

	c.Stimulus.Message = messageOrDefault(c.Stimulus.Message, DefaultStimulusMessage)
	c.Shoutout.Message = messageOrDefault(c.Shoutout.Message, DefaultShoutoutMessage)
	c.Stimulus.RewardTitle = strings.TrimSpace(StripControl(c.Stimulus.RewardTitle))
	c.Stimulus.Prompt = strings.TrimSpace(StripControl(c.Stimulus.Prompt))

	// Preset names: lowercase, no blanks or duplicates, order kept.
	seenPreset := make(map[string]bool, len(c.Filters.Presets))
	presets := c.Filters.Presets[:0]
	for _, p := range c.Filters.Presets {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || seenPreset[p] {
			continue
		}
		seenPreset[p] = true
		presets = append(presets, p)
	}
	c.Filters.Presets = presets

	// Disabled commands: resolved to canonical names, no blanks or duplicates.
	// Unknown names are kept for Validate to report.
	seenCmd := make(map[string]bool, len(c.Commands.Disabled))
	disabled := c.Commands.Disabled[:0]
	for _, name := range c.Commands.Disabled {
		name = strings.ToLower(strings.TrimSpace(name))
		if canon, ok := canonicalCommand[name]; ok {
			name = canon
		}
		if name == "" || seenCmd[name] {
			continue
		}
		seenCmd[name] = true
		disabled = append(disabled, name)
	}
	c.Commands.Disabled = disabled

	// A fresh slice, so DefaultEightBallResponses is never modified.
	cleanedFun := make([]string, 0, len(c.Fun.EightBallResponses))
	for _, r := range c.Fun.EightBallResponses {
		if r = strings.TrimSpace(StripControl(r)); r != "" {
			cleanedFun = append(cleanedFun, r)
		}
	}
	if len(cleanedFun) == 0 {
		cleanedFun = DefaultEightBallResponses
	}
	c.Fun.EightBallResponses = cleanedFun

	cleaned := c.Loyalty.BlockedUsers[:0]
	for _, login := range c.Loyalty.BlockedUsers {
		login = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(login), "@")))
		if login != "" {
			cleaned = append(cleaned, login)
		}
	}
	c.Loyalty.BlockedUsers = cleaned
}

// messageOrDefault cleans a chat message, returning def when it is blank.
func messageOrDefault(s, def string) string {
	s = strings.TrimSpace(StripControl(s))
	if s == "" {
		return def
	}
	return s
}

// StripControl turns line breaks (including Unicode's NEL and line and
// paragraph separators) and tabs into spaces, and drops other control
// characters and bidi overrides, which could reorder how a line reads.
func StripControl(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\u0085' || r == ' ' || r == ' ':
			return ' '
		case unicode.IsControl(r), isBidiControl(r):
			return -1
		default:
			return r
		}
	}, s)
}

// isBidiControl reports whether r is a bidi embedding, override or isolate.
// The plain direction marks (U+200E, U+200F) are left alone.
func isBidiControl(r rune) bool {
	return r >= '‪' && r <= '‮' || r >= '⁦' && r <= '⁩'
}

// TrimInvisibleLeft drops leading whitespace and invisible format characters
// (zero-width spaces, BOMs), which can hide what a line starts with.
func TrimInvisibleLeft(s string) string {
	return strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
	})
}

// StartsWithCommandSigil reports whether Twitch would run s as a chat command
// ("/ban", ".timeout").
func StartsWithCommandSigil(s string) bool {
	s = TrimInvisibleLeft(s)
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".")
}

// Validate checks the config for consistency. Run Normalize first.
func (c *Config) Validate() error {
	if c.Twitch.Channel == "" {
		return fmt.Errorf("twitch.channel is required")
	}
	if c.Auth.ClientID == "" {
		return fmt.Errorf("auth.client_id is required; create a Public app at https://dev.twitch.tv/console/apps, then run `lightspeed --auth`")
	}
	// A non-positive interval would never award anything.
	if c.Loyalty.Enabled && c.Loyalty.IntervalSeconds <= 0 {
		return fmt.Errorf("loyalty.interval_seconds must be > 0 when loyalty.enabled")
	}
	if c.Shoutout.MinRaidViewers < 0 {
		return fmt.Errorf("shoutout.min_raid_viewers must be >= 0")
	}
	if c.Gamble.WinChance < 0 || c.Gamble.WinChance > 1 {
		return fmt.Errorf("gamble.win_chance must be between 0 and 1")
	}
	// Negative takes points on a win; huge values overflow the payout.
	if c.Gamble.PayoutMultiplier < 0 || c.Gamble.PayoutMultiplier > 1000 {
		return fmt.Errorf("gamble.payout_multiplier must be between 0 and 1000")
	}
	if err := validatePrefix(c.Commands.Prefix); err != nil {
		return err
	}
	switch c.Filters.ProfanityAction {
	case "delete", "timeout", "warn":
	default:
		return fmt.Errorf("filters.profanity_action must be delete|timeout|warn")
	}
	// Helix treats a duration <= 0 as a permanent ban, and caps timeouts at 14
	// days.
	if c.Filters.ProfanityAction == "timeout" {
		if c.Filters.TimeoutSeconds <= 0 {
			return fmt.Errorf("filters.timeout_seconds must be > 0 when profanity_action is \"timeout\" (a non-positive duration is a permanent ban)")
		}
		if c.Filters.TimeoutSeconds > 1209600 {
			return fmt.Errorf("filters.timeout_seconds must be <= 1209600 (Twitch's 14-day timeout cap)")
		}
	}
	for _, p := range c.Filters.BlockedPatterns {
		if _, err := regexp.Compile(p); err != nil {
			return fmt.Errorf("filters.blocked_patterns has an invalid pattern %q: %v", p, err)
		}
	}
	for _, p := range c.Filters.Presets {
		if !isFilterPreset(p) {
			return fmt.Errorf("filters.presets contains unknown preset %q", p)
		}
	}
	for _, name := range c.Commands.Disabled {
		if _, ok := canonicalCommand[name]; !ok {
			return fmt.Errorf("commands.disabled contains unknown command %q", name)
		}
	}
	seen := make(map[string]bool, len(c.Commands.Custom))
	for _, cc := range c.Commands.Custom {
		if cc.Name == "" {
			return fmt.Errorf("a custom command is missing a name")
		}
		if cc.Response == "" {
			return fmt.Errorf("custom command %q has an empty response", cc.Name)
		}
		if StartsWithCommandSigil(cc.Response) {
			return fmt.Errorf("custom command %q response may not start with '/' or '.'. Twitch would run it as a chat command", cc.Name)
		}
		// Dispatch always picks the built-in, so the custom one would never run.
		if _, builtin := canonicalCommand[cc.Name]; builtin {
			return fmt.Errorf("custom command %q shadows a built-in command", cc.Name)
		}
		if seen[cc.Name] {
			return fmt.Errorf("custom command %q is defined more than once", cc.Name)
		}
		seen[cc.Name] = true
	}
	if c.Stimulus.Enabled {
		if !c.Loyalty.Enabled {
			return fmt.Errorf("stimulus.enabled requires loyalty.enabled (the stimulus grants loyalty points)")
		}
		if c.Stimulus.RewardTitle == "" {
			return fmt.Errorf("stimulus.reward_title is required when stimulus.enabled")
		}
		if c.Stimulus.Cost <= 0 {
			return fmt.Errorf("stimulus.cost must be > 0 (Twitch requires a positive channel-point cost)")
		}
		if c.Stimulus.Points <= 0 {
			return fmt.Errorf("stimulus.points must be > 0")
		}
	}
	for _, t := range c.Timers {
		if t.IntervalSeconds <= 0 {
			return fmt.Errorf("timer %q needs interval_seconds > 0", t.Name)
		}
		if t.Message == "" {
			return fmt.Errorf("timer %q has an empty message", t.Name)
		}
		if StartsWithCommandSigil(t.Message) {
			return fmt.Errorf("timer %q message may not start with '/' or '.'. Twitch would run it as a chat command", t.Name)
		}
	}
	return nil
}

// maxPrefixRunes bounds the command prefix; a long one is a typo.
const maxPrefixRunes = 5

// validatePrefix checks that viewers can type the command prefix: no spaces
// or invisible characters, and no '/' or '.', which Twitch's chat claims for
// its own commands.
func validatePrefix(p string) error {
	if n := len([]rune(p)); n == 0 || n > maxPrefixRunes {
		return fmt.Errorf("commands.prefix must be 1 to %d characters", maxPrefixRunes)
	}
	for _, r := range p {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || isBidiControl(r) {
			return fmt.Errorf("commands.prefix may not contain spaces or invisible characters")
		}
	}
	if StartsWithCommandSigil(p) {
		return fmt.Errorf("commands.prefix may not start with '/' or '.'. Twitch's chat treats those as its own commands")
	}
	return nil
}

// LoadForEdit returns the config as written on disk, without normalizing, for
// the config editor. A missing file yields the defaults. A file that doesn't
// parse is an error: editing defaults in its place would overwrite it.
func LoadForEdit(path string) (*Config, error) {
	var c Config
	c.applyDefaults()
	if _, err := toml.DecodeFile(path, &c); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s could not be read; fix it in a text editor first: %w", path, err)
	}
	return &c, nil
}

// Save writes the config as TOML, replacing the file atomically. Mode 0600
// applies on Unix; Windows ignores it.
func Save(path string, c *Config) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return err
	}
	return fsutil.WriteFile(path, buf.Bytes(), 0o600)
}
