//go:build !tinygo && !wasm

package codemode

import "github.com/maximhq/bifrost/core/schemas"

// Profile is how one code mode language presents itself to the model: the texts of the four
// code mode tools, the stub files it documents servers with, and the hints it answers with.
// An engine returns the same Profile for its whole life; nothing may modify it.
type Profile struct {
	StubExtension   string                                             // extension of a stub file, e.g. ".pyi"
	SourceExtension string                                             // extension a model may write on a stub path, stripped when no tool keeps it, e.g. ".py"
	FenceLanguage   string                                             // language tag of the fence around a stub or docs reply, e.g. "python"
	CommentPrefix   string                                             // starts a comment line in a stub, e.g. "#"
	Texts           func(level schemas.CodeModeBindingLevel) ToolTexts // the tool descriptions at a binding level
	Signatures      func(stub Stub) string                             // the compact stub readToolFile returns
	Docs            func(stub Stub) string                             // the full documentation getToolDocs returns
	CallExample     func(server, tool string) string                   // a call to a server's tool as a script writes it
	ShadowedGlobals []string                                           // globals a code mode server bound under the same name hides, e.g. "json"
	NoDataDetail    string                                             // what a run that produced nothing lacked, e.g. "no print output and no result variable"
	NoDataHints     []string                                           // hints for a run that produced nothing
}

// ToolTexts are the descriptions of the code mode tools at one binding level.
type ToolTexts struct {
	ListToolFiles        string // the listToolFiles description
	ReadToolFile         string // the readToolFile description
	ReadToolFileFileName string // the readToolFile fileName parameter description
	ExecuteToolCode      string // the executeToolCode description
	ExecuteToolCodeCode  string // the executeToolCode code parameter description
}

// Stub is what a stub or docs renderer documents: one server, or one of its tools.
type Stub struct {
	Server       string             // the server's name
	Tools        []schemas.ChatTool // the tools to document
	Names        map[string]string  // raw tool name -> callable name, for every tool of the server
	ToolLevel    bool               // whether the stub documents one tool rather than the server
	Instructions string             // the server's instructions as a comment block, "" for none
	Hidden       []string           // the profile's ShadowedGlobals a code mode server is bound under, nil for none
}
