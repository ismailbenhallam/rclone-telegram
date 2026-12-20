package telegram

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/rclone/rclone/fs/config/obscure"
)

// Values of the mode option.
const (
	modeAccount = "account"
	modeBot     = "bot"
)

// publicBotAPI is the Bot API server run by Telegram.
const publicBotAPI = "https://api.telegram.org"

var (
	botTokenRe = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)
	botChatRe  = regexp.MustCompile(`^(-?[0-9]+|@[A-Za-z0-9_]+)$`)
)

// botConfig is the validated configuration of bot mode.
type botConfig struct {
	token  string // secret: never log it
	url    string // server address without a trailing slash
	public bool   // url is Telegram's own server, with its lower limits
	chat   string
	thread int64
}

// botMode reports whether the remote uses a bot.
func (o *Options) botMode() (bool, error) {
	switch o.Mode {
	case "", modeAccount:
		return false, nil
	case modeBot:
		return true, nil
	}
	return false, fmt.Errorf("telegram: unknown mode %q (use %q or %q)", o.Mode, modeAccount, modeBot)
}

// parseBotConfig checks the bot_* options. Its errors never contain the
// token.
func parseBotConfig(o *Options) (*botConfig, error) {
	if o.BotToken == "" {
		return nil, errors.New("telegram: bot mode needs bot_token")
	}
	token, err := obscure.Reveal(o.BotToken)
	if err != nil {
		return nil, errors.New("telegram: cannot decode bot_token: set it with rclone config, or pass it through rclone obscure first")
	}
	c := &botConfig{token: strings.TrimSpace(token), chat: strings.TrimSpace(o.BotChatID), thread: o.BotThreadID}
	if !botTokenRe.MatchString(c.token) {
		return nil, errors.New("telegram: bot_token does not look like a bot token (123456:ABC...)")
	}
	if c.chat == "" {
		return nil, errors.New("telegram: bot mode needs bot_chat_id")
	}
	if !botChatRe.MatchString(c.chat) {
		return nil, fmt.Errorf("telegram: invalid bot_chat_id %q: use a numeric ID or @username", c.chat)
	}
	if c.thread < 0 {
		return nil, fmt.Errorf("telegram: invalid bot_thread_id %d", c.thread)
	}
	raw := strings.TrimRight(strings.TrimSpace(o.BotAPIURL), "/")
	if raw == "" {
		raw = publicBotAPI
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("telegram: invalid bot_api_url: use an address such as http://127.0.0.1:8081")
	}
	c.url = raw
	c.public = strings.EqualFold(u.Hostname(), "api.telegram.org")
	return c, nil
}
