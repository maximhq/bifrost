package schemas

import "testing"

func billing(m CancelBillingMode) *CancelBillingMode { return &m }

// openAIRow mirrors what we measured on OpenAI: only stored unary Responses run to completion.
var openAIRow = &ModelCapabilities{CancelBilling: map[string]CancelBilling{
	"chat_completions": {Unary: billing(CancelBillingNone), Stream: billing(CancelBillingNone), UnaryStored: billing(CancelBillingNone), StreamStored: billing(CancelBillingNone)},
	"responses":        {Unary: billing(CancelBillingNone), Stream: billing(CancelBillingNone), UnaryStored: billing(CancelBillingFull), StreamStored: billing(CancelBillingNone)},
}}

// vertexClaudeRow uses only the default entry.
var vertexClaudeRow = &ModelCapabilities{CancelBilling: map[string]CancelBilling{
	CancelBillingDefaultAPI: {Unary: billing(CancelBillingFull), Stream: billing(CancelBillingPartial)},
}}

func TestCancelBillingFor(t *testing.T) {
	cases := []struct {
		name           string
		caps           *ModelCapabilities
		api            string
		stream, stored bool
		want           CancelBillingMode
	}{
		{"nil record is unknown", nil, "responses", false, true, ""},
		{"stored unary responses is full", openAIRow, "responses", false, true, CancelBillingFull},
		{"unstored unary responses is none", openAIRow, "responses", false, false, CancelBillingNone},
		{"stored stream responses is none", openAIRow, "responses", true, true, CancelBillingNone},
		{"stored chat is none", openAIRow, "chat_completions", false, true, CancelBillingNone},
		{"api missing from row with no default is unknown", openAIRow, "text_completions", false, false, ""},
		{"default covers chat", vertexClaudeRow, "chat_completions", false, false, CancelBillingFull},
		{"default covers stream", vertexClaudeRow, "responses", true, true, CancelBillingPartial},
		{"stored falls back to plain field", vertexClaudeRow, "", false, true, CancelBillingFull},
		{"api entry without the field falls back to default", &ModelCapabilities{CancelBilling: map[string]CancelBilling{
			"responses":             {Stream: billing(CancelBillingNone)},
			CancelBillingDefaultAPI: {Unary: billing(CancelBillingFull)},
		}}, "responses", false, false, CancelBillingFull},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.caps.CancelBillingFor(tc.api, tc.stream, tc.stored); got != tc.want {
				t.Fatalf("CancelBillingFor(%q, stream=%v, stored=%v) = %q, want %q", tc.api, tc.stream, tc.stored, got, tc.want)
			}
		})
	}
}

func TestCompletesOnClientDisconnect(t *testing.T) {
	ifBilled := &ClientDisconnectPolicy{Unary: ClientDisconnectCompleteIfBilled, Stream: ClientDisconnectCompleteIfBilled}
	cases := []struct {
		name           string
		policy         *ClientDisconnectPolicy
		caps           *ModelCapabilities
		api            string
		stream, stored bool
		want           bool
	}{
		{"nil policy cancels", nil, vertexClaudeRow, "chat_completions", false, false, false},
		{"empty policy cancels", &ClientDisconnectPolicy{}, vertexClaudeRow, "chat_completions", false, false, false},
		{"complete unary keeps running", &ClientDisconnectPolicy{Unary: ClientDisconnectComplete}, nil, "chat_completions", false, false, true},
		{"complete unary does not apply to streams", &ClientDisconnectPolicy{Unary: ClientDisconnectComplete}, nil, "chat_completions", true, false, false},
		{"complete stream keeps running", &ClientDisconnectPolicy{Stream: ClientDisconnectComplete}, nil, "chat_completions", true, false, true},
		{"if billed: full keeps running", ifBilled, vertexClaudeRow, "chat_completions", false, false, true},
		{"if billed: partial cancels", ifBilled, vertexClaudeRow, "chat_completions", true, false, false},
		{"if billed: stored responses keeps running", ifBilled, openAIRow, "responses", false, true, true},
		{"if billed: unstored responses cancels", ifBilled, openAIRow, "responses", false, false, false},
		{"if billed: unknown model cancels", ifBilled, nil, "chat_completions", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CompletesOnClientDisconnect(tc.policy, tc.caps, tc.api, tc.stream, tc.stored); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClientDisconnectPolicyValidate(t *testing.T) {
	valid := []*ClientDisconnectPolicy{nil, {}, {Unary: ClientDisconnectCancel, Stream: ClientDisconnectComplete}, {Unary: ClientDisconnectCompleteIfBilled}}
	for _, p := range valid {
		if err := p.Validate(); err != nil {
			t.Fatalf("Validate(%+v) = %v, want nil", p, err)
		}
	}
	if err := (&ClientDisconnectPolicy{Stream: "finish"}).Validate(); err == nil {
		t.Fatal("Validate accepted an unknown mode")
	}
}

func TestClientDisconnectPolicyIsDefault(t *testing.T) {
	if !(*ClientDisconnectPolicy)(nil).IsDefault() || !(&ClientDisconnectPolicy{Unary: ClientDisconnectCancel}).IsDefault() {
		t.Fatal("nil and all-cancel policies must be default")
	}
	if (&ClientDisconnectPolicy{Stream: ClientDisconnectCompleteIfBilled}).IsDefault() {
		t.Fatal("a policy with a non-cancel mode is not default")
	}
}

func TestClientDisconnectProbeLifetime(t *testing.T) {
	ctx, cancel := NewBifrostContextWithCancel(t.Context())
	child := NewBifrostContext(ctx, NoDeadline)
	ctx.SetClientDisconnectProbe(func() bool { return true })
	if !child.ProbeClientDisconnect() {
		t.Fatal("derived request missed the transport probe")
	}
	cancel()
	if child.ProbeClientDisconnect() || ctx.ProbeClientDisconnect() {
		t.Fatal("ended request retained access to the client socket")
	}
}
