package config

import (
	"errors"
	"regexp"
	"strings"
)

type Feishu struct {
	AppID                 string   `yaml:"app_id"`
	AppSecret             string   `yaml:"app_secret"`
	UserOpenID            string   `yaml:"user_open_id"`
	BotOpenID             string   `yaml:"bot_open_id"`
	GroupChatIDs          []string `yaml:"group_chat_ids"`
	GroupNoMentionChatIDs []string `yaml:"group_no_mention_chat_ids"`
}

var (
	feishuAppID  = regexp.MustCompile(`^cli_[A-Za-z0-9]{1,64}$`)
	feishuOpenID = regexp.MustCompile(`^ou_[A-Za-z0-9]{1,64}$`)
	feishuChatID = regexp.MustCompile(`^oc_[A-Za-z0-9]{1,64}$`)
)

func (f Feishu) Validate() error {
	if !feishuAppID.MatchString(f.AppID) {
		return errors.New("feishu.app_id must be a cli_ ID")
	}
	if f.AppSecret == "" || strings.TrimSpace(f.AppSecret) != f.AppSecret || strings.ContainsAny(f.AppSecret, "\r\n\x00") {
		return errors.New("feishu.app_secret must be a non-empty single line without surrounding whitespace")
	}
	if !feishuOpenID.MatchString(f.UserOpenID) {
		return errors.New("feishu.user_open_id must be an app-scoped ou_ ID")
	}
	if !feishuOpenID.MatchString(f.BotOpenID) || f.BotOpenID == f.UserOpenID {
		return errors.New("feishu.bot_open_id must be a distinct app-scoped ou_ ID")
	}
	if len(f.GroupChatIDs) > 32 {
		return errors.New("feishu.group_chat_ids supports at most 32 groups")
	}
	seen := make(map[string]bool, len(f.GroupChatIDs))
	for _, chat := range f.GroupChatIDs {
		if !feishuChatID.MatchString(chat) || seen[chat] {
			return errors.New("feishu.group_chat_ids must contain distinct oc_ IDs")
		}
		seen[chat] = true
	}
	for _, chat := range f.GroupNoMentionChatIDs {
		if !seen[chat] {
			return errors.New("feishu.group_no_mention_chat_ids must contain distinct IDs from feishu.group_chat_ids")
		}
		delete(seen, chat)
	}
	return nil
}
