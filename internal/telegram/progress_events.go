package telegram

// Registry activity details are already bounded display labels, not tool payloads.
func toolActivityLine(name, detail string) string {
	var label string
	switch name {
	case "read_file":
		label = "🔍 查看"
	case "write_file":
		label = "✏️ 编辑"
	case "run_shell":
		return "⌨️ " + detail
	case "send_telegram_media":
		return "📎 发送 Telegram 附件"
	case "list_skills":
		return "📚 查询技能列表"
	case "load_skill":
		label = "📖 加载技能"
	default:
		return ""
	}
	if detail != "" {
		label += " " + detail
	}
	return label
}
