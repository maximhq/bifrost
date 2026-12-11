# Changelog

## 20261211-2145

- Restricted the gateway-root Anthropic Messages alias to the exact path so batch requests stay outside the Messages handler.
- Omitted unknown context sizes from the Anthropic model list when the provider reports a zero context length.
- Added Anthropic harness coverage for the root aliases and context length fallback, and clarified the Claude Code model-listing docs.
