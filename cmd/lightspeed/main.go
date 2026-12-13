// Command lightspeed runs the chatbot.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/NotTsunami/lightspeed/internal/auth"
	"github.com/NotTsunami/lightspeed/internal/bot"
	"github.com/NotTsunami/lightspeed/internal/buildinfo"
	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/eventsub"
	"github.com/NotTsunami/lightspeed/internal/fsutil"
	"github.com/NotTsunami/lightspeed/internal/helix"
	"github.com/NotTsunami/lightspeed/internal/logging"
	"github.com/NotTsunami/lightspeed/internal/store"
)

func log() *zap.SugaredLogger { return zap.S().Named("main") }

func main() {
	if err := run(); err != nil {
		log().Errorw("lightspeed stopped", "err", err)
		os.Exit(1)
	}
}

// run returns instead of exiting so deferred cleanup, above all the final
// database flush, always runs.
func run() error {
	configPath := flag.String("config", "config.toml", "path to TOML config file")
	doAuth := flag.Bool("auth", false, "run the interactive device-code login and exit")
	debug := flag.Bool("debug", false, "enable debug logging")
	logFormat := flag.String("log-format", "console", "log output format: console (readable) or json (for log collectors)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("lightspeed", buildinfo.Version())
		return nil
	}

	logger, err := logging.Setup(*logFormat, *debug)
	if err != nil {
		// No logger yet, so report it the way flag reports a bad flag.
		fmt.Fprintln(os.Stderr, "lightspeed:", err)
		os.Exit(2)
	}
	defer func() { _ = logger.Sync() }() // Sync errors on consoles are noise

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	botAuth := auth.Config{ClientID: cfg.Auth.ClientID, Scopes: auth.BotScopes, TokenPath: cfg.Auth.TokenPath}
	if *doAuth {
		fmt.Println("The bot will chat as whichever Twitch account approves this. To use a separate bot account, log in to Twitch as that account first.")
		return login(ctx, botAuth)
	}

	// One bot per database. A second would double every reply and award, and the
	// two would use up each other's single-use refresh tokens.
	unlock, err := fsutil.Lock(cfg.Database.Path + ".lock")
	switch {
	case errors.Is(err, fsutil.ErrLocked):
		return fmt.Errorf("another lightspeed is already running on %s", cfg.Database.Path)
	case err != nil:
		return fmt.Errorf("lock the database: %w", err)
	}
	defer unlock()

	tok, botUser, err := openToken(ctx, botAuth)
	switch {
	case errors.Is(err, auth.ErrNoToken):
		return errors.New("not logged in; run `lightspeed --auth` once to authorize")
	case errors.Is(err, auth.ErrReauthRequired):
		return fmt.Errorf("%w; run `lightspeed --auth` to log in again", err)
	case err != nil:
		return fmt.Errorf("auth: %w", err)
	}
	if missing := tok.MissingScopes(requiredChatScopes); len(missing) > 0 {
		return fmt.Errorf("the bot token is missing %s, which chat needs; run `lightspeed --auth` to re-authorize", strings.Join(missing, ", "))
	}
	if missing := tok.MissingScopes(auth.BotScopes); len(missing) > 0 {
		log().Warnw("the bot token lacks some optional permissions; run `lightspeed --auth` to grant them", "missing", strings.Join(missing, ","))
	}

	// A login Twitch rejects for good stops the bot: it could only fail from
	// then on, while looking alive.
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	go func() {
		if err := tok.RunRefresher(ctx); err != nil {
			fail(fmt.Errorf("%w; run `lightspeed --auth` to log in again", err))
		}
	}()

	st, err := store.Open(cfg.Database.Path)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			log().Errorw("final database save failed; the last few seconds of points may be lost", "err", err)
		}
	}()

	hx := helix.New(cfg.Auth.ClientID, tok.AccessToken, &http.Client{Timeout: 15 * time.Second})
	broadcasterID, err := channelID(ctx, hx, cfg.Twitch.Channel, botUser)
	if err != nil {
		return err
	}
	b, err := bot.New(ctx, cfg, st, hx.Channel(broadcasterID, botUser.UserID), broadcasterID,
		bot.Account{ID: botUser.UserID, Login: botUser.Login})
	if err != nil {
		return err
	}
	es := eventsub.New("", hx, eventSubSpecs(broadcasterID, botUser.UserID), b.HandleEvent)

	log().Infow("starting lightspeed", "version", buildinfo.Version(), "channel", cfg.Twitch.Channel, "chatting_as", botUser.Login)
	// Returns once nothing is left that could write to the store, which the
	// deferred Close then saves for the last time.
	b.Run(es.Run)
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	log().Infow("shutting down")
	return nil
}

// requiredChatScopes must be on the bot token.
var requiredChatScopes = []string{"user:read:chat", "user:write:chat"}

// login runs the interactive device login and caches the token.
func login(ctx context.Context, cfg auth.Config) error {
	m, err := auth.Open(cfg)
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	id, err := m.DeviceLogin(ctx)
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	fmt.Printf("Authorized as %s. Token saved to %s.\n", id.Login, cfg.TokenPath)
	return nil
}

// openToken loads a cached token, refreshes it if needed, and validates it
// with Twitch, returning the account it belongs to. With nothing cached the
// error is auth.ErrNoToken.
func openToken(ctx context.Context, cfg auth.Config) (*auth.Manager, auth.Identity, error) {
	m, err := auth.Open(cfg)
	if err != nil {
		return nil, auth.Identity{}, err
	}
	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := m.Ensure(checkCtx); err != nil {
		return nil, auth.Identity{}, err
	}
	id, err := m.Validate(checkCtx)
	if err != nil {
		return nil, auth.Identity{}, err
	}
	return m, id, nil
}

// channelID looks up the channel's user ID. When the bot runs as the channel
// owner's own account, that is the bot's ID.
func channelID(ctx context.Context, hx *helix.Client, channel string, botUser auth.Identity) (string, error) {
	if strings.EqualFold(channel, botUser.Login) {
		return botUser.UserID, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	broadcaster, err := hx.GetUserByLogin(lookupCtx, channel)
	switch {
	case errors.Is(err, helix.ErrUserNotFound):
		return "", fmt.Errorf("twitch.channel %q is not a Twitch account", channel)
	case err != nil:
		return "", fmt.Errorf("look up the channel: %w", err)
	}
	return broadcaster.ID, nil
}

// eventSubSpecs returns the bot session's subscriptions, all of which the
// bot's own login may create. Subs and gifts arrive as chat notifications.
func eventSubSpecs(broadcasterID, botID string) []eventsub.SubSpec {
	channel := map[string]string{"broadcaster_user_id": broadcasterID}
	chat := map[string]string{"broadcaster_user_id": broadcasterID, "user_id": botID}
	return []eventsub.SubSpec{
		{Type: "channel.chat.message", Version: "1", Condition: chat},
		{Type: "channel.chat.notification", Version: "1", Condition: chat},
		{Type: "channel.follow", Version: "2", Condition: map[string]string{"broadcaster_user_id": broadcasterID, "moderator_user_id": botID}},
		{Type: "channel.raid", Version: "1", Condition: map[string]string{"to_broadcaster_user_id": broadcasterID}},
		{Type: "stream.online", Version: "1", Condition: channel},
		{Type: "stream.offline", Version: "1", Condition: channel},
		{Type: "channel.shared_chat.begin", Version: "1", Condition: channel},
		{Type: "channel.shared_chat.end", Version: "1", Condition: channel},
	}
}
