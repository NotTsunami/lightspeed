package bot

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/NotTsunami/lightspeed/internal/chattext"
	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/store"
)

// customCommand is a text command: one from the config file, or one a
// moderator added from chat, which is kept in the database.
type customCommand struct {
	config.CustomCommand
	fromChat bool
}

// Limits on the commands added from chat. The config file's commands are the
// owner's and aren't held to them.
const (
	chatCommandCooldown = 5 // seconds, for the whole channel
	maxChatCommands     = 200
	maxCommandNameLen   = 25
	maxResponseRunes    = 400
)

// loadCustomCommands merges the config file's commands with those added from
// chat. A chat command whose name the config file or a built-in has since
// taken is left out; it stays in the database.
func loadCustomCommands(cfg *config.Config, st *store.Store) (map[string]customCommand, error) {
	custom := make(map[string]customCommand, len(cfg.Commands.Custom))
	for _, cc := range cfg.Commands.Custom {
		custom[cc.Name] = customCommand{CustomCommand: cc}
	}
	saved, err := st.Commands()
	if err != nil {
		return nil, err
	}
	for _, c := range saved {
		_, builtin := config.CanonicalCommand(c.Name)
		if _, taken := custom[c.Name]; taken || builtin {
			log().Warnw("a command added from chat has the name of a built-in or config-file command, which runs instead", "command", c.Name)
			continue
		}
		custom[c.Name] = chatCommand(c.Name, c.Response)
	}
	return custom, nil
}

func chatCommand(name, response string) customCommand {
	return customCommand{
		CustomCommand: config.CustomCommand{Name: name, Response: response, CooldownSeconds: chatCommandCooldown},
		fromChat:      true,
	}
}

func (b *Bot) customCommand(name string) (customCommand, bool) {
	b.customMu.RLock()
	defer b.customMu.RUnlock()
	cc, ok := b.custom[name]
	return cc, ok
}

// cmdCustom runs a custom command, honoring its mod-only gate and cooldown.
func (b *Bot) cmdCustom(m Message, cmd string) {
	cc, ok := b.customCommand(cmd)
	if !ok {
		return
	}
	if cc.ModOnly && !isPrivileged(m.User.Badges) {
		return
	}
	// An exempt chatter's use neither waits for the cooldown nor restarts it.
	if !isExempt(m.User.Badges) && !b.customCD.try(cmd, seconds(cc.CooldownSeconds), time.Now()) {
		return
	}
	b.say(b.expand(cc.CustomCommand, m))
}

// expand fills in a custom response. The {count} counter only increments when
// the response uses it.
func (b *Bot) expand(cc config.CustomCommand, m Message) string {
	out := cc.Response
	out = strings.ReplaceAll(out, "{user}", m.User.DisplayName)
	out = strings.ReplaceAll(out, "{channel}", b.cfg.Twitch.Channel)
	if strings.Contains(out, "{count}") {
		count, err := b.store.IncrCounter(store.CommandCounter(cc.Name))
		if err == nil {
			out = strings.ReplaceAll(out, "{count}", fmt.Sprint(count))
		}
	}
	return out
}

// cmdCommand handles the mod-only `!command add|edit|remove <name> [response]`.
// It manages only the commands added from chat: a built-in or a config-file
// command can't be replaced or removed here.
func (b *Bot) cmdCommand(m Message, args []string) {
	const usage = "usage: command add|edit <name> <response>, or command remove <name>"
	if len(args) < 2 {
		b.reply(m, usage)
		return
	}
	verb := strings.ToLower(args[0])
	if verb != "add" && verb != "edit" && verb != "remove" {
		b.reply(m, usage)
		return
	}
	prefix := b.cfg.Commands.Prefix
	name, ok := commandName(args[1], prefix)
	if !ok {
		b.reply(m, fmt.Sprintf("a command name is 1 to %d letters, digits or underscores.", maxCommandNameLen))
		return
	}
	// From here the name is safe to repeat: it holds nothing but [a-z0-9_].
	shown := prefix + name
	if _, builtin := config.CanonicalCommand(name); builtin {
		b.reply(m, shown+" is a built-in command.")
		return
	}

	b.customMu.Lock()
	defer b.customMu.Unlock()
	existing, exists := b.custom[name]
	switch {
	case exists && !existing.fromChat:
		b.reply(m, shown+" is set in the config file; change it there.")
	case verb == "add" && exists:
		b.reply(m, shown+" already exists; use edit to change it.")
	case verb != "add" && !exists:
		b.reply(m, shown+" doesn't exist.")
	case verb == "remove":
		if err := b.store.DeleteCommand(name); err != nil {
			log().Errorw("could not remove a command", "command", name, "err", err)
			b.reply(m, "I couldn't remove "+shown+". Try again.")
			return
		}
		delete(b.custom, name)
		log().Infow("command removed from chat", "command", name, "by", m.User.Name)
		b.reply(m, shown+" removed.")
	default:
		if verb == "add" && b.chatCommandsLocked() >= maxChatCommands {
			b.reply(m, fmt.Sprintf("there are already %d commands added from chat; remove one first.", maxChatCommands))
			return
		}
		response, problem := commandResponse(strings.Join(args[2:], " "), prefix)
		if problem != "" {
			b.reply(m, problem)
			return
		}
		if err := b.store.SaveCommand(name, response); err != nil {
			log().Errorw("could not save a command", "command", name, "err", err)
			b.reply(m, "I couldn't save "+shown+". Try again.")
			return
		}
		b.custom[name] = chatCommand(name, response)
		log().Infow("command saved from chat", "command", name, "by", m.User.Name)
		if exists {
			b.reply(m, shown+" updated.")
		} else {
			b.reply(m, shown+" added.")
		}
	}
}

// chatCommandsLocked counts the commands added from chat. Caller holds
// customMu.
func (b *Bot) chatCommandsLocked() int {
	n := 0
	for _, cc := range b.custom {
		if cc.fromChat {
			n++
		}
	}
	return n
}

// commandName reads a command name typed in chat, with or without the prefix.
// Only lowercase ASCII letters, digits and underscores are accepted, so a name
// can't hide characters or carry text the bot would repeat.
func commandName(arg, prefix string) (string, bool) {
	name := strings.ToLower(strings.TrimPrefix(arg, prefix))
	if len(name) == 0 || len(name) > maxCommandNameLen {
		return "", false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return "", false
		}
	}
	return name, true
}

// commandResponse cleans a response typed in chat. A response the bot
// shouldn't say on anyone's command comes back as a problem, worded for chat.
func commandResponse(text, prefix string) (response, problem string) {
	text = strings.TrimSpace(chattext.StripControl(text))
	start := chattext.TrimInvisibleLeft(text)
	switch {
	case start == "":
		return "", "a command needs a response."
	case utf8.RuneCountInString(text) > maxResponseRunes:
		return "", fmt.Sprintf("that response is too long; keep it under %d characters.", maxResponseRunes)
	// '/' and '.' are Twitch's own commands. Lightspeed ignores its own lines,
	// but another bot in the channel sharing the prefix would take one starting
	// with it as a command from this bot, a moderator.
	case chattext.StartsWithCommandSigil(start) || strings.HasPrefix(start, prefix):
		return "", fmt.Sprintf("a response can't start with '/', '.' or %s.", prefix)
	}
	return text, ""
}
