package fixture

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// TestInputRequiredContinuationAndTerminalStates verifies continuation and terminal state permutations.
func TestInputRequiredContinuationAndTerminalStates(t *testing.T) {
	handler := a2asrv.NewHandler(newExecutor())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	first, err := handler.SendMessage(ctx, sendRequest("start lifecycle", "", ""))
	if err != nil {
		t.Fatalf("SendMessage(start lifecycle) error = %v", err)
	}
	primary, ok := first.(*a2a.Task)
	if !ok {
		t.Fatalf("SendMessage(start lifecycle) result type = %T, want *a2a.Task", first)
	}
	if primary.Status.State != a2a.TaskStateInputRequired {
		t.Fatalf("initial state = %s, want %s", primary.Status.State, a2a.TaskStateInputRequired)
	}

	continued, err := handler.SendMessage(ctx, sendRequest("continue: 3 days", primary.ContextID, primary.ID))
	if err != nil {
		t.Fatalf("SendMessage(continue) error = %v", err)
	}
	continuedTask, ok := continued.(*a2a.Task)
	if !ok {
		t.Fatalf("SendMessage(continue) result type = %T, want *a2a.Task", continued)
	}
	if continuedTask.ID != primary.ID || continuedTask.ContextID != primary.ContextID {
		t.Fatalf("continuation IDs = (%s, %s), want (%s, %s)", continuedTask.ID, continuedTask.ContextID, primary.ID, primary.ContextID)
	}
	if continuedTask.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("continuation state = %s, want %s", continuedTask.Status.State, a2a.TaskStateCompleted)
	}
	if err := validateFixtureTravelPack(continuedTask.Artifacts); err != nil {
		t.Fatalf("continuation travel pack = %v", err)
	}

	for _, test := range []struct {
		name  string
		text  string
		state a2a.TaskState
	}{
		{name: "failed", text: "fail task", state: a2a.TaskStateFailed},
		{name: "rejected", text: "reject task", state: a2a.TaskStateRejected},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := handler.SendMessage(ctx, sendRequest(test.text, primary.ContextID, ""))
			if err != nil {
				t.Fatalf("SendMessage() error = %v", err)
			}
			task, ok := result.(*a2a.Task)
			if !ok {
				t.Fatalf("SendMessage() result type = %T, want *a2a.Task", result)
			}
			if task.ContextID != primary.ContextID {
				t.Fatalf("task context = %s, want %s", task.ContextID, primary.ContextID)
			}
			if task.Status.State != test.state {
				t.Fatalf("task state = %s, want %s", task.Status.State, test.state)
			}
			if task.Status.Message == nil || messageText(task.Status.Message) == "" {
				t.Fatal("terminal task status has no Agent message")
			}
		})
	}
}

// sendRequest creates a task request with optional continuation identifiers.
func sendRequest(text, contextID string, taskID a2a.TaskID) *a2a.SendMessageRequest {
	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	message.ContextID = contextID
	message.TaskID = taskID
	return &a2a.SendMessageRequest{Message: message}
}

// validateFixtureTravelPack verifies the continuation produced each intended fixture medium.
func validateFixtureTravelPack(artifacts []*a2a.Artifact) error {
	if len(artifacts) < 4 {
		return fmt.Errorf("artifact count %d, want at least 4", len(artifacts))
	}
	media := map[string]bool{}
	for _, artifact := range artifacts {
		for _, part := range artifact.Parts {
			media[part.MediaType] = true
			if part.Filename == "lisbon-itinerary.txt" && !strings.Contains(string(part.Raw()), "Day 3") {
				return fmt.Errorf("itinerary file is incomplete")
			}
		}
	}
	for _, mediaType := range []string{"text/plain", "image/jpeg", "video/mp4"} {
		if !media[mediaType] {
			return fmt.Errorf("missing %s artifact", mediaType)
		}
	}
	return nil
}

// TestStreamExecutionSurvivesSubscriberDisconnect verifies future events remain available after disconnect.
func TestStreamExecutionSurvivesSubscriberDisconnect(t *testing.T) {
	executor := &executor{
		streamStepDelay:   100 * time.Millisecond,
		cancelWindowDelay: time.Second,
	}
	handler := a2asrv.NewHandler(executor)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	message := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("interruptible stream"))
	message.ContextID = a2a.NewContextID()
	request := &a2a.SendMessageRequest{Message: message}

	var taskID a2a.TaskID
	for event, err := range handler.SendStreamingMessage(ctx, request) {
		if err != nil {
			t.Fatalf("SendStreamingMessage() error = %v", err)
		}
		if artifact, ok := event.(*a2a.TaskArtifactUpdateEvent); ok {
			taskID = artifact.TaskID
			break
		}
	}
	if taskID == "" {
		t.Fatal("stream ended before the first artifact")
	}

	ongoing, err := handler.GetTask(ctx, &a2a.GetTaskRequest{ID: taskID})
	if err != nil {
		t.Fatalf("GetTask() error = %v", err)
	}
	if ongoing.Status.State != a2a.TaskStateWorking {
		t.Fatalf("task state after disconnect = %s, want %s", ongoing.Status.State, a2a.TaskStateWorking)
	}

	var sawCheckpointTwo, sawCompleted bool
	for event, err := range handler.SubscribeToTask(ctx, &a2a.SubscribeToTaskRequest{ID: taskID}) {
		if err != nil {
			t.Fatalf("SubscribeToTask() error = %v", err)
		}
		switch value := event.(type) {
		case *a2a.TaskArtifactUpdateEvent:
			if value.Append && messageTextFromParts(value.Artifact.Parts) == "; checkpoint 2" {
				sawCheckpointTwo = true
			}
		case *a2a.TaskStatusUpdateEvent:
			if value.Status.State == a2a.TaskStateCompleted {
				sawCompleted = true
			}
		}
	}
	if !sawCheckpointTwo || !sawCompleted {
		t.Fatalf("resubscription future events: checkpoint2=%t completed=%t", sawCheckpointTwo, sawCompleted)
	}
}

// messageTextFromParts returns the first text part for stream assertions.
func messageTextFromParts(parts a2a.ContentParts) string {
	if len(parts) == 0 {
		return ""
	}
	return parts[0].Text()
}

// A server started WithAuthorizationLog records the Authorization header of
// every protocol call in order; one started without it records none.
func TestAuthorizationLogRecordsEveryProtocolCall(t *testing.T) {
	call := func(t *testing.T, server *Server, authorization string) {
		t.Helper()
		endpoint := strings.TrimSuffix(server.CardURL, a2asrv.WellKnownAgentCardPath) + "/jsonrpc"
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"missing"}}`))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		if authorization != "" {
			request.Header.Set("Authorization", authorization)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
	}

	logged, err := Start("127.0.0.1:0", "127.0.0.1", WithAuthorizationLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logged.Close() })
	call(t, logged, "Bearer first")
	call(t, logged, "")
	call(t, logged, "Bearer second")
	if got, want := logged.Authorizations(), []string{"Bearer first", "", "Bearer second"}; !slices.Equal(got, want) {
		t.Fatalf("Authorizations() = %q, want %q", got, want)
	}

	plain, err := Start("127.0.0.1:0", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Close() })
	call(t, plain, "Bearer ignored")
	if got := plain.Authorizations(); len(got) != 0 {
		t.Fatalf("Authorizations() without the option = %q, want none", got)
	}
}

// A server told to RejectNext answers that many protocol calls 401 with an
// invalid_token challenge and records them with their method; later calls run
// again, and ResetCalls drops the log and any rejection still pending.
func TestRejectNextAnswersUnauthorizedAndRecordsTheCall(t *testing.T) {
	server, err := Start("127.0.0.1:0", "127.0.0.1", WithAuthorizationLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	endpoint := strings.TrimSuffix(server.CardURL, a2asrv.WellKnownAgentCardPath) + "/jsonrpc"
	call := func(t *testing.T, authorization string) (int, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"GetTask","params":{"id":"missing"}}`))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", authorization)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.StatusCode, response.Header.Get("WWW-Authenticate")
	}

	server.RejectNext(1)
	if status, challenge := call(t, "Bearer refused"); status != http.StatusUnauthorized || challenge != `Bearer error="invalid_token"` {
		t.Fatalf("rejected call = %d %q, want 401 with an invalid_token challenge", status, challenge)
	}
	if status, _ := call(t, "Bearer accepted"); status != http.StatusOK {
		t.Fatalf("call after the rejection = %d, want 200", status)
	}
	want := []Call{{Method: "GetTask", Authorization: "Bearer refused"}, {Method: "GetTask", Authorization: "Bearer accepted"}}
	if got := server.Calls(); !slices.Equal(got, want) {
		t.Fatalf("Calls() = %+v, want %+v", got, want)
	}

	server.RejectNext(2)
	server.ResetCalls()
	if status, _ := call(t, "Bearer after reset"); status != http.StatusOK {
		t.Fatalf("call after ResetCalls = %d, want 200: the pending rejections were not dropped", status)
	}
	if got := server.Calls(); len(got) != 1 || got[0].Authorization != "Bearer after reset" {
		t.Fatalf("Calls() after ResetCalls = %+v, want only the call made after it", got)
	}
}

// A server started WithOAuthScheme advertises one authorization-code scheme
// at the given metadata URL, with PKCE and the scopes, and requires it.
func TestOAuthSchemeIsAdvertisedOnTheCard(t *testing.T) {
	server, err := Start("127.0.0.1:0", "127.0.0.1", WithOAuthScheme("https://as.example/.well-known/oauth-authorization-server", "tasks.read"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	response, err := http.Get(server.CardURL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var card a2a.AgentCard
	if err := json.NewDecoder(response.Body).Decode(&card); err != nil {
		t.Fatal(err)
	}
	want := a2a.OAuth2SecurityScheme{
		Oauth2MetadataURL: "https://as.example/.well-known/oauth-authorization-server",
		Flows:             a2a.AuthorizationCodeOAuthFlow{Scopes: map[string]string{"tasks.read": ""}, PKCERequired: true},
	}
	if got := card.SecuritySchemes["user"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("user scheme = %+v, want %+v", got, want)
	}
	if want := (a2a.SecurityRequirementsOptions{{"user": {"tasks.read"}}}); !reflect.DeepEqual(card.SecurityRequirements, want) {
		t.Fatalf("security requirements = %+v, want %+v", card.SecurityRequirements, want)
	}
}
