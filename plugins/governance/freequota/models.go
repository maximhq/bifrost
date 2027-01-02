package freequota

// Complimentary model groups as listed by OpenAI (checked 2026-12-16). Keep exact
// wire IDs: names from /models do not establish enrollment or free eligibility.
// The retired gpt-4.5-preview snapshot is intentionally not admitted.
// Reference: https://help.openai.com/en/articles/10306912-sharing-feedback-evals-and-api-data-with-openai
func modelPool(model string) (string, bool) {
	switch model {
	case "gpt-6.1-sol", "gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.5-2026-04-23", "gpt-5.4-2026-03-05", "gpt-5.2-2025-12-11", "gpt-5.1-2025-11-13", "gpt-5.1-codex", "gpt-5-codex", "gpt-5-2025-08-07", "gpt-5-chat-latest", "gpt-4.1-2025-04-14", "gpt-4o-2024-05-13", "gpt-4o-2024-08-06", "gpt-4o-2024-11-20", "o3-2025-04-16", "o1-preview-2024-09-12", "o1-2024-12-17":
		return "large", true
	case "gpt-5.6-terra", "gpt-5.6-luna", "gpt-5.4-mini-2026-03-17", "gpt-5.4-nano-2026-03-17", "gpt-5.1-codex-mini", "gpt-5-mini-2025-08-07", "gpt-5-nano-2025-08-07", "gpt-4.1-mini-2025-04-14", "gpt-4.1-nano-2025-04-14", "gpt-4o-mini-2024-07-18", "o4-mini-2025-04-16", "o1-mini-2024-09-12", "codex-mini-latest":
		return "small", true
	default:
		return "", false
	}
}
