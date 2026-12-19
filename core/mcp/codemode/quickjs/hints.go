//go:build !tinygo && !wasm

package quickjs

// hintsFor returns hints for a failed run's model-facing message.
func hintsFor(message, source string, servers []string) []string {
	return []string{}
}
