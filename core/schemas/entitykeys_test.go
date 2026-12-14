package schemas

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestContextEntityKeysMergesEntitySetAndBuiltIns(t *testing.T) {
	ctx := context.WithValue(context.Background(), BifrostContextKeyGovernanceEntities, []EntityRef{
		{Type: EntityTypeTeam, ID: "t1", Name: "Platform"},
		{Type: "region", ID: "emea", Name: "EMEA"},
	})
	ctx = context.WithValue(ctx, BifrostContextKeyGovernanceTeamID, "t1")
	ctx = context.WithValue(ctx, BifrostContextKeyGovernanceTeamIDs, []string{"t1", "t2"})
	ctx = context.WithValue(ctx, BifrostContextKeyGovernanceCustomerID, "c1")

	assert.Equal(t, []string{"team:t1", "region:emea", "team:t2", "customer:c1"}, ContextEntityKeys(ctx))
	assert.Equal(t, []string{"team:Platform", "region:EMEA"}, ContextEntityNameKeys(ctx))
	assert.Nil(t, ContextEntityKeys(context.Background()))
}

func TestEntityTypesOfKeys(t *testing.T) {
	assert.Equal(t, []string{"region", "team"}, EntityTypesOfKeys([]string{"team:t1", "region:emea", "team:t2", "bad"}))
	assert.Nil(t, EntityTypesOfKeys(nil))
}
