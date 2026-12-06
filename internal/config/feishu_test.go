package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadFeishu(t *testing.T) {
	const feishu = "feishu: {app_id: cli_fixture, app_secret: synthetic-value, user_open_id: ou_actor, bot_open_id: ou_bot, group_chat_ids: [oc_group]}\n"
	const telegram = "telegram: {token: 'test:only', chat_id: 12, user_id: 34, group_chat_ids: [-100123]}\n"
	const noMention = ", group_no_mention_chat_ids: [oc_group]"

	t.Run("Feishu alone", func(t *testing.T) {
		cfg, err := Load(configFile(t, feishu, 0600))
		require.NoError(t, err)
		require.NotNil(t, cfg.Feishu)
		assert.Equal(t, "cli_fixture", cfg.Feishu.AppID)
		assert.Equal(t, "ou_actor", cfg.Feishu.UserOpenID)
		assert.Equal(t, []string{"oc_group"}, cfg.Feishu.GroupChatIDs)
		assert.Empty(t, cfg.Feishu.GroupNoMentionChatIDs)
		assert.Empty(t, cfg.Telegram.Token)
	})
	t.Run("Telegram compatibility and coexistence", func(t *testing.T) {
		before, err := Load(configFile(t, telegram, 0600))
		require.NoError(t, err)
		assert.Nil(t, before.Feishu)
		after, err := Load(configFile(t, telegram+feishu, 0600))
		require.NoError(t, err)
		require.NotNil(t, after.Feishu)
		assert.Equal(t, before.Telegram, after.Telegram)
		enabled, err := Load(configFile(t, telegram+strings.Replace(feishu, "}", noMention+"}", 1), 0600))
		require.NoError(t, err)
		require.NotNil(t, enabled.Feishu)
		assert.Equal(t, []string{"oc_group"}, enabled.Feishu.GroupNoMentionChatIDs)
		assert.Equal(t, after.Feishu.GroupChatIDs, enabled.Feishu.GroupChatIDs)
		assert.Equal(t, after.Feishu.UserOpenID, enabled.Feishu.UserOpenID)
		assert.Equal(t, before.Telegram, enabled.Telegram)
	})
	t.Run("private credential file", func(t *testing.T) {
		_, err := Load(configFile(t, feishu, 0644))
		require.ErrorContains(t, err, "0600")
		assert.NotContains(t, err.Error(), "synthetic-value")
	})
	for _, tc := range []struct{ name, old, replacement string }{
		{"unknown setting", "app_id:", "unknown:"},
		{"wrong app ID", "cli_fixture", "ou_fixture"},
		{"empty secret", "synthetic-value", "''"},
		{"same actor and bot", "ou_bot", "ou_actor"},
		{"invalid group", "oc_group", "ou_group"},
		{"duplicate group", "oc_group", "oc_group, oc_group"},
		{"no mention unlisted group", "}", ", group_no_mention_chat_ids: [oc_other]}"},
		{"no mention without allowed groups", "group_chat_ids: [oc_group]", "group_no_mention_chat_ids: [oc_group]"},
		{"duplicate no mention group", "}", ", group_no_mention_chat_ids: [oc_group, oc_group]}"},
		{"invalid no mention group", "}", ", group_no_mention_chat_ids: [ou_group]}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(configFile(t, strings.Replace(feishu, tc.old, tc.replacement, 1), 0600))
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "synthetic-value")
		})
	}
}
