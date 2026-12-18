//go:build !tinygo && !wasm

package codemode

import "github.com/maximhq/bifrost/core/schemas"

// Profile is how one code mode language presents itself to the model: the texts of the four
// code mode tools, how it writes a tool call, and the hints it answers with.
// An engine returns the same Profile for its whole life; nothing may modify it.
type Profile struct {
	Texts        func(level schemas.CodeModeBindingLevel) ToolTexts // the tool descriptions at a binding level
	CallExample  func(server, tool string) string                   // a call to a server's tool as a script writes it
	NoDataDetail string                                             // what a run that produced nothing lacked, e.g. "no print output and no result variable"
	NoDataHints  []string                                           // hints for a run that produced nothing
}

// ToolTexts are the descriptions of the code mode tools at one binding level.
type ToolTexts struct {
	ListToolFiles        string // the listToolFiles description
	ReadToolFile         string // the readToolFile description
	ReadToolFileFileName string // the readToolFile fileName parameter description
	ExecuteToolCode      string // the executeToolCode description
	ExecuteToolCodeCode  string // the executeToolCode code parameter description
}
