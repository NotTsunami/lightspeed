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
	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/eventsub"
	"github.com/NotTsunami/lightspeed/internal/filters"
	"github.com/NotTsunami/lightspeed/internal/fsutil"
	"github.com/NotTsunami/lightspeed/internal/helix"
	"github.com/NotTsunami/lightspeed/internal/logging"
	"github.com/NotTsunami/lightspeed/internal/loyalty"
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
	doAuthBroadcaster := flag.Bool("auth-broadcaster", false, "authorize the channel owner's account for the stimulus redeem and exit")
	debug := flag.Bool("debug", false, "enable debug logging")
	logFormat := flag.String("log-format", "console", "log output format: console (readable) or json (for log collectors)")
	flag.Parse()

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

	// --auth and --auth-broadcaster each run one device login and exit. The bot
	// chats as whichever account approves --auth; the broadcaster token covers
	// the one thing only the channel owner can authorize, the stimulus redeem.
	botAuth := auth.Config{ClientID: cfg.Auth.ClientID, Scopes: auth.BotScopes, TokenPath: cfg.Auth.TokenPath}
	broadcasterAuth := auth.Config{ClientID: cfg.Auth.ClientID, Scopes: auth.BroadcasterScopes, TokenPath: cfg.Auth.BroadcasterTokenPath}
	if *doAuth {
		fmt.Println("The bot will chat as whichever Twitch account approves this. To use a separate bot account, log in to Twitch as that account first.")
		return login(ctx, botAuth, "")
	}
	if *doAuthBroadcaster {
		fmt.Printf("Approve this while logged in to Twitch as %s (the channel owner).\n", cfg.Twitch.Channel)
		return login(ctx, broadcasterAuth, cfg.Twitch.Channel)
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

	flushStop := make(chan struct{})
	go st.RunFlusher(2*time.Second, flushStop)
	defer close(flushStop)

	lm := loyalty.New(st, cfg.Loyalty, botUser.Login) // the bot never earns its own points
	fe := filters.New(cfg.Filters)

	hx := helix.New(cfg.Auth.ClientID, tok.AccessToken, &http.Client{Timeout: 15 * time.Second})
	broadcasterID, err := channelID(ctx, hx, cfg.Twitch.Channel, botUser)
	if err != nil {
		return err
	}
	api := twitchAPI{hx: hx, broadcasterID: broadcasterID, actorID: botUser.UserID}
	b := bot.New(cfg, st, fe, lm, bot.Deps{
		Chat:          api,
		Moderator:     api,
		Info:          api,
		Chatters:      api,
		Shoutouts:     api,
		BroadcasterID: broadcasterID,
		BotID:         botUser.UserID,
	})
	syncStreamState(ctx, hx, b, cfg, broadcasterID)
	go watchStreamState(ctx, hx, b, broadcasterID)
	go lm.Run(ctx)
	go b.RunTimers(ctx)

	// Lurkers earn too: poll the chatter list (needs the bot to be a mod).
	if cfg.Loyalty.Enabled {
		go pollChatters(ctx, api, lm, cfg.Loyalty.IntervalSeconds)
	}

	if cfg.Stimulus.Enabled {
		startStimulus(ctx, cfg, b, broadcasterAuth, broadcasterID)
	}

	es := eventsub.New("", hx, eventSubSpecs(broadcasterID, botUser.UserID), b.HandleEvent).Named("bot")
	go runEventSub(ctx, es, "bot")

	log().Infow("starting lightspeed", "channel", cfg.Twitch.Channel, "chatting_as", botUser.Login)
	if err := b.Run(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	log().Infow("shutting down")
	return nil
}

// requiredChatScopes must be on the bot token.
var requiredChatScopes = []string{"user:read:chat", "user:write:chat"}

// login runs the interactive device login for one token cache. wantLogin,
// when set, is the only account allowed to approve it.
func login(ctx context.Context, cfg auth.Config, wantLogin string) error {
	m, err := auth.Open(cfg)
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	id, err := m.DeviceLogin(ctx, wantLogin)
	switch {
	case errors.Is(err, auth.ErrWrongAccount):
		return fmt.Errorf("%w. Nothing was saved. Log in to Twitch as %s in your browser (a private window works), then run this again", err, wantLogin)
	case err != nil:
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

// startStimulus turns on the stimulus redeem. It runs on the channel owner's
// token: only that account can create a reward and settle its redemptions. Any
// failure leaves the redeem off and the rest of the bot running.
func startStimulus(ctx context.Context, cfg *config.Config, b *bot.Bot, authCfg auth.Config, broadcasterID string) {
	const hint = "run `lightspeed --auth-broadcaster` and approve as the channel owner"
	tok, owner, err := openToken(ctx, authCfg)
	switch {
	case errors.Is(err, auth.ErrNoToken), errors.Is(err, auth.ErrReauthRequired):
		log().Warnw("stimulus.enabled, but the channel owner has not authorized it; the redeem is off. To enable it, " + hint)
		return
	case err != nil:
		log().Errorw("stimulus: could not use the channel owner's login; the redeem is off", "err", err)
		return
	case owner.UserID != broadcasterID:
		log().Errorw("stimulus: the broadcaster token belongs to another account; the redeem is off. To fix it, "+hint,
			"authorized_as", owner.Login, "channel", cfg.Twitch.Channel)
		return
	}

	hx := helix.New(cfg.Auth.ClientID, tok.AccessToken, &http.Client{Timeout: 15 * time.Second})
	rewardID, err := ensureCustomReward(ctx, hx, broadcasterID, cfg.Stimulus)
	if err != nil {
		log().Errorw("stimulus: could not ensure the channel-point reward; the redeem is off", "err", err)
		return
	}
	b.SetStimulus(rewardID, twitchAPI{hx: hx, broadcasterID: broadcasterID})
	log().Infow("stimulus redeem ready", "reward", cfg.Stimulus.RewardTitle, "reward_id", rewardID, "points", cfg.Stimulus.Points)

	// A token Twitch no longer accepts ends its session: the redeem's EventSub
	// connection is closed rather than left retrying with a dead login.
	ctx, stop := context.WithCancel(ctx)
	go func() {
		if err := tok.RunRefresher(ctx); err != nil {
			log().Errorw("the channel owner's login is no longer valid; the stimulus redeem is off. To fix it, "+hint+", then restart", "err", err)
			stop()
		}
	}()
	es := eventsub.New("", hx, []eventsub.SubSpec{{
		Type:    "channel.channel_points_custom_reward_redemption.add",
		Version: "1",
		Condition: map[string]string{
			"broadcaster_user_id": broadcasterID,
			"reward_id":           rewardID,
		},
	}}, b.HandleEvent).Named("broadcaster")
	go runEventSub(ctx, es, "broadcaster")
}

// ensureCustomReward reuses this app's reward with the configured title or
// creates it. A title taken by another app's reward makes creation fail.
func ensureCustomReward(ctx context.Context, hx *helix.Client, broadcasterID string, cfg config.StimulusConfig) (string, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	rewards, err := hx.GetCustomRewards(lookupCtx, broadcasterID, true)
	if err != nil {
		return "", fmt.Errorf("list rewards: %w", err)
	}
	for _, r := range rewards {
		if strings.EqualFold(r.Title, cfg.RewardTitle) {
			return r.ID, nil
		}
	}
	created, err := hx.CreateCustomReward(lookupCtx, broadcasterID, cfg.RewardTitle, cfg.Cost, cfg.Prompt)
	if err != nil {
		return "", fmt.Errorf("create reward %q (is the title already used by a reward this app doesn't own?): %w", cfg.RewardTitle, err)
	}
	return created.ID, nil
}

// syncStreamState reads the live and shared-chat state from Helix. If the live
// check fails, the stream is assumed live so viewers keep earning.
func syncStreamState(ctx context.Context, hx *helix.Client, b *bot.Bot, cfg *config.Config, broadcasterID string) {
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, live, err := hx.StreamStartedAt(checkCtx, broadcasterID)
	if err != nil {
		log().Warnw("could not check whether the stream is live; assuming it is", "err", err)
		live = true
	}
	b.SetLive(live)
	if !live {
		log().Infow("stream is offline; timers and point awards wait for it to go live")
	}
	if cfg.Twitch.IgnoreSharedChat {
		if active, err := hx.SharedChatActive(checkCtx, broadcasterID); err == nil {
			b.SetSharedChat(active)
		} else {
			log().Debugw("could not check shared chat state", "err", err)
		}
	}
}

// watchStreamState re-checks the live state every 3 minutes, catching
// stream.online/offline events missed while EventSub was down.
func watchStreamState(ctx context.Context, hx *helix.Client, b *bot.Bot, broadcasterID string) {
	t := time.NewTicker(3 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			_, live, err := hx.StreamStartedAt(checkCtx, broadcasterID)
			cancel()
			if err == nil {
				b.SetLive(live)
			}
		}
	}
}

// runEventSub runs one EventSub session until ctx is cancelled.
func runEventSub(ctx context.Context, es *eventsub.Client, label string) {
	if err := es.Run(ctx); err != nil && ctx.Err() == nil {
		log().Errorw("eventsub stopped", "session", label, "err", err)
	}
}

// twitchAPI adapts the Helix client to the bot's interfaces for one channel.
// actorID is the account that chats and moderates (unused for the broadcaster
// client, which only manages redemptions).
type twitchAPI struct {
	hx                     *helix.Client
	broadcasterID, actorID string
}

func (a twitchAPI) SendChatMessage(ctx context.Context, text string) error {
	return a.hx.SendChatMessage(ctx, a.broadcasterID, a.actorID, text)
}

func (a twitchAPI) Delete(ctx context.Context, messageID string) error {
	return a.hx.DeleteMessage(ctx, a.broadcasterID, a.actorID, messageID)
}

func (a twitchAPI) Timeout(ctx context.Context, userID string, seconds int, reason string) error {
	return a.hx.Timeout(ctx, a.broadcasterID, a.actorID, userID, seconds, reason)
}

func (a twitchAPI) Uptime(ctx context.Context) (time.Duration, bool, error) {
	started, live, err := a.hx.StreamStartedAt(ctx, a.broadcasterID)
	if err != nil || !live {
		return 0, live, err
	}
	return time.Since(started), true, nil
}

func (a twitchAPI) FollowAge(ctx context.Context, userID string) (time.Duration, bool, error) {
	since, following, err := a.hx.FollowedAt(ctx, a.broadcasterID, userID)
	if err != nil || !following {
		return 0, following, err
	}
	return time.Since(since), true, nil
}

func (a twitchAPI) UserID(ctx context.Context, login string) (string, bool, error) {
	u, err := a.hx.GetUserByLogin(ctx, login)
	if errors.Is(err, helix.ErrUserNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return u.ID, true, nil
}

func (a twitchAPI) Chatters(ctx context.Context) ([]bot.Chatter, error) {
	users, err := a.hx.GetChatters(ctx, a.broadcasterID, a.actorID)
	if err != nil {
		return nil, err
	}
	out := make([]bot.Chatter, len(users))
	for i, u := range users {
		out[i] = bot.Chatter{ID: u.ID, Login: u.Login}
	}
	return out, nil
}

func (a twitchAPI) Lookup(ctx context.Context, login string) (bot.ShoutoutTarget, error) {
	u, err := a.hx.GetUserByLogin(ctx, login)
	if err != nil {
		return bot.ShoutoutTarget{}, err
	}
	t := bot.ShoutoutTarget{ID: u.ID, Login: u.Login, Name: u.Name}
	if ch, err := a.hx.GetChannel(ctx, u.ID); err == nil {
		t.Game, t.Title = ch.Game, ch.Title
	}
	return t, nil
}

func (a twitchAPI) Shoutout(ctx context.Context, toID string) error {
	return a.hx.Shoutout(ctx, a.broadcasterID, toID, a.actorID)
}

func (a twitchAPI) UpdateRedemption(ctx context.Context, rewardID, redemptionID, status string) error {
	return a.hx.UpdateRedemptionStatus(ctx, a.broadcasterID, rewardID, redemptionID, status)
}

// pollChatters marks everyone in chat active, so lurkers earn too. It polls at
// the loyalty interval, at most a minute apart, starting immediately.
func pollChatters(ctx context.Context, api twitchAPI, lm *loyalty.Manager, intervalSeconds int) {
	interval := time.Duration(intervalSeconds) * time.Second
	if interval <= 0 || interval > time.Minute {
		interval = time.Minute
	}

	failing := false
	poll := func() {
		if !lm.Earning() {
			return // nobody earns while offline
		}
		pollCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		chatters, err := api.Chatters(pollCtx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			// Warn once per outage, not every poll.
			if !failing {
				log().Warnw("could not list chatters; lurkers won't earn points until this recovers (the bot must be a moderator)", "err", err)
				failing = true
			}
			return
		}
		if failing {
			log().Infow("chatter list available again")
			failing = false
		}
		for _, u := range chatters {
			lm.MarkActive(u.ID, u.Login)
		}
		log().Debugw("marked chatters active", "count", len(chatters))
	}

	poll()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			poll()
		}
	}
}
