package texttokens

// DefaultChatBudget is the local estimated token threshold for chat.
const DefaultChatBudget = 200_000

// ChatBudget returns the configured threshold or the default for unset callers.
func ChatBudget(configured int64) int64 {
	if configured > 0 {
		return configured
	}
	return DefaultChatBudget
}
