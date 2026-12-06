package logstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/migrator"
	"gorm.io/gorm"
)

type UsageEvent struct {
	LogID            string    `gorm:"column:log_id;primaryKey"`
	Timestamp        time.Time `gorm:"column:timestamp"`
	ObjectType       string    `gorm:"column:object_type"`
	Status           string    `gorm:"column:status"`
	Provider         string    `gorm:"column:provider"`
	Model            string    `gorm:"column:model"`
	VirtualKeyID     *string   `gorm:"column:virtual_key_id"`
	SelectedKeyID    *string   `gorm:"column:selected_key_id"`
	PromptTokens     int       `gorm:"column:prompt_tokens"`
	CompletionTokens int       `gorm:"column:completion_tokens"`
	TotalTokens      int       `gorm:"column:total_tokens"`
	CachedReadTokens int       `gorm:"column:cached_read_tokens"`
	Cost             *float64  `gorm:"column:cost"`
	InputCost        float64   `gorm:"column:input_cost"`
	OutputCost       float64   `gorm:"column:output_cost"`
	AdditionalCost   float64   `gorm:"column:additional_cost"`
}

func (UsageEvent) TableName() string { return "usage_events" }

type UsageReader interface {
	GetUsageEvent(context.Context, string) (*UsageEvent, error)
}

func (s *RDBLogStore) GetUsageEvent(ctx context.Context, logID string) (*UsageEvent, error) {
	if s.db.Dialector.Name() != "sqlite" {
		return nil, fmt.Errorf("usage events are only supported by sqlite")
	}
	var event UsageEvent
	if err := s.db.WithContext(ctx).Where("log_id = ?", logID).First(&event).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &event, nil
}

const usageEventColumns = "log_id, timestamp, object_type, status, provider, model, virtual_key_id, selected_key_id, prompt_tokens, completion_tokens, total_tokens, cached_read_tokens, cost, input_cost, output_cost, additional_cost"
const usageLogColumns = "id, timestamp, object_type, status, provider, model, virtual_key_id, selected_key_id, prompt_tokens, completion_tokens, total_tokens, cached_read_tokens, cost, input_cost, output_cost, additional_cost"
const usageNewColumns = "NEW.id, NEW.timestamp, NEW.object_type, NEW.status, NEW.provider, NEW.model, NEW.virtual_key_id, NEW.selected_key_id, NEW.prompt_tokens, NEW.completion_tokens, NEW.total_tokens, NEW.cached_read_tokens, NEW.cost, NEW.input_cost, NEW.output_cost, NEW.additional_cost"

const usageEventUpsert = ` ON CONFLICT(log_id) DO UPDATE SET
 timestamp=excluded.timestamp, object_type=excluded.object_type, status=excluded.status,
 provider=excluded.provider, model=excluded.model, virtual_key_id=excluded.virtual_key_id,
 selected_key_id=excluded.selected_key_id, prompt_tokens=excluded.prompt_tokens,
 completion_tokens=excluded.completion_tokens, total_tokens=excluded.total_tokens,
 cached_read_tokens=excluded.cached_read_tokens, cost=excluded.cost,
 input_cost=excluded.input_cost, output_cost=excluded.output_cost,
 additional_cost=excluded.additional_cost`

func migrationSQLiteUsageEvents(ctx context.Context, db *gorm.DB, _ schemas.Logger) error {
	opts := *migrator.DefaultOptions
	opts.UseTransaction = true
	m := migrator.New(db, &opts, []*migrator.Migration{{
		ID: "logs_sqlite_usage_events_v1",
		Migrate: func(tx *gorm.DB) error {
			if tx.Dialector.Name() != "sqlite" {
				return nil
			}
			tx = tx.WithContext(ctx)
			if err := tx.Exec(`CREATE TABLE IF NOT EXISTS usage_events (
 log_id TEXT PRIMARY KEY, timestamp DATETIME NOT NULL, object_type TEXT NOT NULL,
 status TEXT NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL,
 virtual_key_id TEXT, selected_key_id TEXT,
 prompt_tokens INTEGER NOT NULL, completion_tokens INTEGER NOT NULL,
 total_tokens INTEGER NOT NULL, cached_read_tokens INTEGER NOT NULL,
 cost REAL, input_cost REAL NOT NULL, output_cost REAL NOT NULL,
 additional_cost REAL NOT NULL)`).Error; err != nil {
				return err
			}
			if err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_usage_events_timestamp ON usage_events(timestamp)").Error; err != nil {
				return err
			}
			for _, action := range []string{"INSERT", "UPDATE"} {
				name := "logs_usage_events_insert"
				if action == "UPDATE" {
					name = "logs_usage_events_update"
				}
				statement := fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS %s AFTER %s ON logs
 WHEN NEW.status IN ('success', 'error', 'cancelled') BEGIN
 INSERT INTO usage_events (%s) VALUES (%s)%s; END`, name, action, usageEventColumns, usageNewColumns, usageEventUpsert)
				if err := tx.Exec(statement).Error; err != nil {
					return err
				}
			}
			return tx.Exec(`INSERT INTO usage_events (` + usageEventColumns + `) SELECT ` + usageLogColumns + ` FROM logs WHERE status IN ('success', 'error', 'cancelled') ON CONFLICT(log_id) DO NOTHING`).Error
		},
		Rollback: func(*gorm.DB) error {
			return fmt.Errorf("usage events are durable and cannot be rolled back without data loss")
		},
	}})
	return m.Migrate()
}
