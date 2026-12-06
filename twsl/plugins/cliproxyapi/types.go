package cliproxyapi

import "errors"

var (
	// ErrNotFound means no virtual key has the requested id.
	ErrNotFound = errors.New("credential not found")
	// ErrInvalidRequest means the request body or query is malformed.
	ErrInvalidRequest = errors.New("invalid request")
	// ErrUnsupportedURL means an api-call asked for something other than a known quota probe.
	ErrUnsupportedURL = errors.New("unsupported upstream url")
	// ErrUnsupportedReset means there is no Bifrost equivalent for CPA's cooldown reset.
	// OSS keeps quota failures per request and has no persisted cooldown to clear.
	ErrUnsupportedReset = errors.New("reset is unsupported by this adapter")
)

// CredentialsResponse mirrors CPA's credentials listing response.
type CredentialsResponse struct {
	Files []CredentialFile `json:"files"`
}

// CredentialFile is a Bifrost virtual key in CPA's credential shape. Values such as
// the virtual key secret are never part of this struct.
type CredentialFile struct {
	ID            string   `json:"id"`
	AuthIndex     string   `json:"auth_index"`
	Name          string   `json:"name"`
	Provider      string   `json:"provider"`
	Label         string   `json:"label,omitempty"`
	Status        string   `json:"status"`
	StatusMessage string   `json:"status_message,omitempty"`
	Disabled      bool     `json:"disabled"`
	Unavailable   bool     `json:"unavailable"`
	Source        string   `json:"source"`
	Email         string   `json:"email,omitempty"`
	Models        []string `json:"models,omitempty"`
}

// ModelsResponse mirrors CPA's per-credential model listing response.
type ModelsResponse struct {
	Models []Model `json:"models"`
}

// Model is one model id, as CPA returns it.
type Model struct {
	ID string `json:"id"`
}

// APICallRequest mirrors CPA's authenticated upstream call request.
type APICallRequest struct {
	AuthIndex string            `json:"auth_index"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Header    map[string]string `json:"header,omitempty"`
	Data      string            `json:"data,omitempty"`
}

// APICallResponse mirrors CPA's authenticated upstream call response. Body is a
// JSON document encoded as a string, exactly as CPA returns it.
type APICallResponse struct {
	StatusCode int                 `json:"status_code"`
	Header     map[string][]string `json:"header,omitempty"`
	Body       string              `json:"body"`
}

// ResetResponse mirrors CPA's cooldown reset response.
type ResetResponse struct {
	Status    string   `json:"status"`
	AuthIndex string   `json:"auth_index"`
	Models    []string `json:"models"`
}
