package telegram

import (
	"context"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testBotToken = "123456:TEST-token_value"

// registeredOptions resolves the options like rclone does, with the
// registered defaults below the given values.
func registeredOptions(t *testing.T, set configmap.Simple) *Options {
	t.Helper()
	info, err := fs.Find("telegram")
	require.NoError(t, err)
	opt := new(Options)
	require.NoError(t, configstruct.Set(fs.ConfigMap(info.Prefix, info.Options, "", set), opt))
	return opt
}

func TestBotOptionDefaults(t *testing.T) {
	opt := registeredOptions(t, configmap.Simple{})
	bot, err := opt.botMode()
	require.NoError(t, err)
	assert.False(t, bot, "account mode is the default")
	assert.Equal(t, modeAccount, opt.Mode)
	assert.Equal(t, publicBotAPI, opt.BotAPIURL)
	assert.Zero(t, opt.BotThreadID)

	info, err := fs.Find("telegram")
	require.NoError(t, err)
	for _, o := range info.Options {
		if o.Name == "bot_token" {
			assert.True(t, o.IsPassword)
		}
		if o.Name == "mode" || len(o.Name) > 4 && o.Name[:4] == "bot_" {
			assert.True(t, o.Advanced, "%s must not add a question to the account setup", o.Name)
		}
	}
}

func TestParseBotConfig(t *testing.T) {
	valid := func() configmap.Simple {
		return configmap.Simple{
			"mode": "bot", "bot_token": obscure.MustObscure(testBotToken), "bot_chat_id": "-1001234567890",
		}
	}
	c, err := parseBotConfig(registeredOptions(t, valid()))
	require.NoError(t, err)
	assert.Equal(t, &botConfig{token: testBotToken, url: publicBotAPI, public: true, chat: "-1001234567890"}, c)

	m := valid()
	m["bot_api_url"], m["bot_chat_id"], m["bot_thread_id"] = "http://127.0.0.1:8081/", "@some_chat", "42"
	c, err = parseBotConfig(registeredOptions(t, m))
	require.NoError(t, err)
	assert.Equal(t, &botConfig{token: testBotToken, url: "http://127.0.0.1:8081", chat: "@some_chat", thread: 42}, c)

	for name, change := range map[string]configmap.Simple{
		"no token":         {"bot_token": ""},
		"plain token":      {"bot_token": testBotToken},
		"malformed token":  {"bot_token": obscure.MustObscure("TEST-token_value")},
		"no chat":          {"bot_chat_id": ""},
		"bad chat":         {"bot_chat_id": "my chat"},
		"negative thread":  {"bot_thread_id": "-1"},
		"URL without host": {"bot_api_url": "127.0.0.1:8081"},
		"URL scheme":       {"bot_api_url": "ftp://127.0.0.1"},
	} {
		m := valid()
		for k, v := range change {
			m[k] = v
		}
		_, err := parseBotConfig(registeredOptions(t, m))
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), "TEST-token", name)
	}
}

func TestBotConfigure(t *testing.T) {
	ctx := context.Background()
	m := configmap.Simple{"mode": "bot", "bot_token": obscure.MustObscure(testBotToken), "bot_chat_id": "5"}
	out, err := configure(ctx, "t", m, fs.ConfigIn{})
	require.NoError(t, err)
	assert.Nil(t, out, "bot mode has no login questions")

	m["bot_chat_id"] = ""
	_, err = configure(ctx, "t", m, fs.ConfigIn{})
	assert.ErrorContains(t, err, "bot_chat_id")

	m["mode"] = "robot"
	_, err = configure(ctx, "t", m, fs.ConfigIn{})
	assert.ErrorContains(t, err, "unknown mode")
	_, err = NewFs(ctx, "t", "", m)
	assert.ErrorContains(t, err, "unknown mode")
}
