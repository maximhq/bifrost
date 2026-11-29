package handlers

import (
	"context"

	"github.com/maximhq/bifrost/core/agent"
	"github.com/maximhq/bifrost/core/schemas"
)

// localAgentManager is the AgentManager the tests wire when the test is not about the manager: it
// hands each write straight to the agent runtime.
type localAgentManager struct {
	runtime *agent.Manager
}

// CreateAgentRegistration creates the registration through the runtime.
func (m localAgentManager) CreateAgentRegistration(ctx context.Context, req agent.CreateRequest) (schemas.AgentRegistrationView, error) {
	return m.runtime.Create(ctx, req)
}

// UpdateAgentRegistration updates the registration through the runtime.
func (m localAgentManager) UpdateAgentRegistration(ctx context.Context, name string, req agent.UpdateRequest) (schemas.AgentRegistrationView, error) {
	return m.runtime.Update(ctx, name, req)
}

// DeleteAgentRegistration deletes the registration through the runtime.
func (m localAgentManager) DeleteAgentRegistration(ctx context.Context, name string) error {
	return m.runtime.Delete(ctx, name)
}
