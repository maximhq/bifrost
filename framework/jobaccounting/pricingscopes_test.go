package jobaccounting

import (
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	cstables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/stretchr/testify/assert"
)

// TestPricingScopesForLog_CarriesBilledAt guards the one pricing input a
// reprice cannot re-derive from anywhere else. Without BilledAt the time-of-day
// engine falls back to the wall clock, so a model on a peak/off-peak schedule
// reprices to a different cost on every pass.
func TestPricingScopesForLog_CarriesBilledAt(t *testing.T) {
	vk := "vk-1"
	userID := "user-1"
	ts := time.Date(2026, 8, 17, 2, 0, 0, 0, time.UTC)

	scopes := PricingScopesForLog(&logstore.Log{
		Timestamp:     ts,
		Provider:      "deepseek",
		SelectedKeyID: "key-1",
		VirtualKeyID:  &vk,
		UserID:        &userID,
	})

	assert.Equal(t, ts, scopes.BilledAt)
	assert.Equal(t, "deepseek", scopes.Provider)
	assert.Equal(t, "key-1", scopes.SelectedKeyID)
	assert.Equal(t, vk, scopes.VirtualKeyID)
	assert.Equal(t, userID, scopes.UserID)
}

func TestPricingScopesForLog_NilEntry(t *testing.T) {
	assert.True(t, PricingScopesForLog(nil).BilledAt.IsZero())
}

// A background response is priced at the rate in force when its create started, so a job settled
// with no time of its own takes the create's. Batch and video rows are priced at settlement, as
// the row they write is stamped then, and keep doing so.
func TestPricingScopesForJob_CreateTimeOnlyForResponses(t *testing.T) {
	created := time.Date(2026, 8, 17, 2, 0, 0, 0, time.UTC)
	job := func(kind string) *cstables.TableProviderJob {
		return &cstables.TableProviderJob{Kind: kind, CreatedAt: created}
	}
	assert.Equal(t, created, pricingScopesForJob(nil, schemas.OpenAI, job(cstables.ProviderJobKindResponse)).BilledAt)
	for _, kind := range []string{cstables.ProviderJobKindBatch, cstables.ProviderJobKindVideo} {
		assert.True(t, pricingScopesForJob(nil, schemas.OpenAI, job(kind)).BilledAt.IsZero(), "%s is priced at settlement", kind)
	}
	read := created.Add(3 * time.Hour)
	assert.Equal(t, read, pricingScopesForJob(&modelcatalog.PricingLookupScopes{BilledAt: read}, schemas.OpenAI, job(cstables.ProviderJobKindResponse)).BilledAt,
		"a time the caller gave is kept")
}

// The aggregate row carries the instant its settlement was priced at, so a reprice, which reads
// BilledAt off the row, charges the same rate. A settlement priced at settlement time keeps it.
func TestAggregateLogIsStampedAtTheInstantItWasPriced(t *testing.T) {
	billed := time.Date(2026, 8, 17, 2, 0, 0, 0, time.UTC)
	now := billed.Add(5 * time.Hour)
	row := buildAggregateLog(JobRequest{Provider: schemas.OpenAI}, &Settlement{BilledAt: billed}, &Outcome{LogID: "priced-earlier"}, now, "")
	assert.Equal(t, billed, row.Timestamp)
	assert.Equal(t, billed, PricingScopesForLog(row).BilledAt, "a reprice charges at the instant the settlement charged")
	row = buildAggregateLog(JobRequest{Provider: schemas.OpenAI}, &Settlement{}, &Outcome{LogID: "priced-now"}, now, "")
	assert.Equal(t, now, row.Timestamp, "a row priced at settlement keeps its settlement time")
}
