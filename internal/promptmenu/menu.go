// Package promptmenu builds the shared platform-neutral incognito selector.
package promptmenu

import (
	"fmt"
	"strconv"
	"strings"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
)

const Prefix = "ip:"
const PageSize = 8
const Confirm = -1
const Heading = "无痕会话：选择要加载的提示词，也可以直接确认不加载。"
const Confirmed = "已进入无痕会话。对话历史照常保留，不提取记忆。"
const AdmissionRejected = "无痕切换未能保存，这条消息未接收。请重新发送 /new 无痕，等提示词选择菜单出现后，再重发未接收的消息。"

func Requested(command chatcommands.Name, args string) bool {
	return command == chatcommands.New && args == "无痕"
}

type Button struct{ Label, Data string }

func Buttons(menu sqlite.IncognitoMenu, page int) []Button {
	pages := max(1, (len(menu.Choices)+PageSize-1)/PageSize)
	page = max(0, min(page, pages-1))
	if menu.Confirmed {
		return nil
	}
	var buttons []Button
	add := func(label string, action int) {
		buttons = append(buttons, Button{label, fmt.Sprintf("%s%s:%d:%d:%d", Prefix, menu.Token, menu.Revision, page, action)})
	}
	for i := page * PageSize; i < min((page+1)*PageSize, len(menu.Choices)); i++ {
		mark := "☐ "
		if menu.Choices[i].Selected {
			mark = "☑ "
		}
		add(mark+chatcommands.LimitLabel(menu.Choices[i].Name, 56), i)
	}
	if page > 0 {
		add("上一页", -2-(page-1))
	}
	if page+1 < pages {
		add("下一页", -2-(page+1))
	}
	var count int
	for _, c := range menu.Choices {
		if c.Selected {
			count++
		}
	}
	if count == 0 {
		add("确认不加载提示词", Confirm)
	} else {
		add(fmt.Sprintf("确认加载 %d 项", count), Confirm)
	}
	return buttons
}

func Parse(value string) (token string, revision int64, page, action int, ok bool) {
	if len(value) > 64 {
		return "", 0, 0, 0, false
	}
	data, found := strings.CutPrefix(value, Prefix)
	fields := strings.Split(data, ":")
	if !found || len(fields) != 4 || !generatedid.Valid(generatedid.Menu, fields[0]) {
		return "", 0, 0, 0, false
	}
	revision, e1 := strconv.ParseInt(fields[1], 10, 64)
	page, e2 := strconv.Atoi(fields[2])
	action, e3 := strconv.Atoi(fields[3])
	if e1 != nil || e2 != nil || e3 != nil || page < 0 {
		return "", 0, 0, 0, false
	}
	if action <= -2 {
		page = -2 - action
	}
	return fields[0], revision, page, action, true
}
