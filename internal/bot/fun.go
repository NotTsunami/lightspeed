package bot

import (
	"math/rand/v2"
	"strings"
)

// cmdEightBall answers a yes/no question with a random 8-ball reply.
func (b *Bot) cmdEightBall(m Message, args []string) {
	responses := b.cfg.Fun.EightBallResponses
	if len(responses) == 0 {
		return
	}
	if len(args) == 0 {
		b.reply(m, "🎱 ask me a yes/no question.")
		return
	}
	answer := responses[rand.IntN(len(responses))]
	b.reply(m, "🎱 "+strings.TrimSpace(answer))
}
