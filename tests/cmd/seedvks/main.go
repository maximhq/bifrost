// Command seedvks bulk-generates virtual keys and stores them encrypted in the
// governance_virtual_keys table.
//
// It reuses the production encrypt package and the TableVirtualKey GORM model so
// the value is encrypted (AES-256-GCM) and the value_hash (SHA-256 of plaintext)
// is computed by the exact same BeforeSave logic the running server uses. The
// encryption key and postgres DSN are read from a Bifrost config.json.
//
// After inserting the keys it gives every prefix-matching key that has no limit of its
// own one with a monthly budget and a rate limit, so the step is idempotent and safe to
// re-run. Use -skip-seed to only give limits to existing keys without inserting new ones.
//
// Example:
//
//	go run ./cmd/seedvks -config /path/to/config.json -count 100000
//	go run ./cmd/seedvks -config /path/to/config.json -skip-seed -prefix loadtest-vk
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"

	bifrost "github.com/maximhq/bifrost/core"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// virtualKeyPrefix mirrors governance.VirtualKeyPrefix; the value format is
// "sk-bf-<uuid>". It is duplicated here to avoid importing the governance plugin
// (which lives in a separate module) into this seeding utility.
const virtualKeyPrefix = "sk-bf-"

// Fixed budget assigned to each seeded virtual key.
const (
	defaultBudgetMaxLimit      = 100.0
	defaultBudgetResetDuration = "1M"
)

// rateLimitParams holds the per-key rate limit values assigned during seeding.
type rateLimitParams struct {
	tokenMaxLimit        int64
	tokenResetDuration   string
	requestMaxLimit      int64
	requestResetDuration string
}

// storeConfig is the subset of a config.json store block needed to build a DSN.
type storeConfig struct {
	Enabled bool   `json:"enabled"`
	Type    string `json:"type"`
	Config  struct {
		Host     string `json:"host"`
		Port     string `json:"port"`
		User     string `json:"user"`
		Password string `json:"password"`
		DBName   string `json:"db_name"`
		SSLMode  string `json:"ssl_mode"`
	} `json:"config"`
}

// fileConfig is the subset of a Bifrost config.json this tool reads.
type fileConfig struct {
	EncryptionKey string      `json:"encryption_key"`
	ConfigStore   storeConfig `json:"config_store"`
}

// loadConfig reads encryption key and config-store connection settings from a
// Bifrost config.json at the given path.
func loadConfig(path string) (fileConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fileConfig{}, fmt.Errorf("read config %q: %w", path, err)
	}
	var cfg fileConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fileConfig{}, fmt.Errorf("parse config %q: %w", path, err)
	}
	return cfg, nil
}

// dsn builds a postgres DSN from the store config.
func (s storeConfig) dsn() (string, error) {
	if s.Type != "postgres" {
		return "", fmt.Errorf("config_store type %q is not postgres", s.Type)
	}
	c := s.Config
	return fmt.Sprintf(
		"postgres://%s:%s@%s:%s/%s?sslmode=%s",
		c.User, c.Password, c.Host, c.Port, c.DBName, c.SSLMode,
	), nil
}

// generateBatch builds a slice of unencrypted TableVirtualKey records. The GORM
// BeforeSave hook encrypts the value and computes the value_hash on insert, so
// these are constructed with plaintext values.
func generateBatch(prefix string, start, n int, now time.Time) []configstoreTables.TableVirtualKey {
	rows := make([]configstoreTables.TableVirtualKey, 0, n)
	for i := 0; i < n; i++ {
		idx := start + i
		rows = append(rows, configstoreTables.TableVirtualKey{
			ID:        uuid.NewString(),
			Name:      fmt.Sprintf("%s-%d", prefix, idx),
			Value:     *schemas.NewSecretVar(virtualKeyPrefix + uuid.NewString()),
			CreatedAt: now,
			UpdatedAt: now,
		})
	}
	return rows
}

// run executes the seeding: connects, initializes encryption, inserts count
// virtual keys in batches (unless skipSeed is set), then gives a limit to every
// prefix-matching key that has none of its own. It returns the number of virtual
// keys inserted.
func run(cfg fileConfig, count, batch int, prefix string, skipSeed bool, rl rateLimitParams) (int, error) {
	if cfg.EncryptionKey == "" {
		return 0, fmt.Errorf("config has no encryption_key; refusing to store plaintext virtual keys")
	}

	encrypt.Init(cfg.EncryptionKey, bifrost.NewDefaultLogger(schemas.LogLevelWarn))
	if !encrypt.IsEnabled() {
		return 0, fmt.Errorf("encryption did not initialize")
	}

	dsn, err := cfg.ConfigStore.dsn()
	if err != nil {
		return 0, err
	}

	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		return 0, fmt.Errorf("open postgres: %w", err)
	}

	now := time.Now().UTC()
	inserted := 0
	if skipSeed {
		log.Printf("skip-seed: not inserting virtual keys; giving limits to existing keys with prefix %q", prefix)
	} else {
		for start := 1; start <= count; start += batch {
			size := batch
			if start+size-1 > count {
				size = count - start + 1
			}
			rows := generateBatch(prefix, start, size, now)
			// CreateInBatches runs BeforeSave per row, which encrypts Value,
			// sets ValueHash, and stamps EncryptionStatus=encrypted.
			if err := db.CreateInBatches(rows, size).Error; err != nil {
				return inserted, fmt.Errorf("insert batch at %d: %w", start, err)
			}
			inserted += size
			log.Printf("inserted %d/%d virtual keys", inserted, count)
		}
	}

	if err := assignLimits(db, prefix+"-%", rl, batch, now); err != nil {
		return inserted, err
	}
	return inserted, nil
}

// assignLimits gives every virtual key whose name matches namePattern and that has no limit of its own (a limit on every
// provider and model) one with the budget and rate limit of the flags. The two share a window when they reset together.
func assignLimits(db *gorm.DB, namePattern string, rl rateLimitParams, batch int, now time.Time) error {
	limited := db.Model(&configstoreTables.TableLimit{}).Select("scope_id").
		Where("scope = ? AND scope_id IS NOT NULL AND provider IS NULL AND model = ?", configstoreTables.ModelConfigScopeVirtualKey, configstoreTables.ModelConfigAllModels)
	var vks []configstoreTables.TableVirtualKey
	if err := db.Session(&gorm.Session{SkipHooks: true}).Select("id", "calendar_aligned").
		Where("name LIKE ? AND id NOT IN (?)", namePattern, limited).
		Find(&vks).Error; err != nil {
		return fmt.Errorf("list virtual keys without a limit: %w", err)
	}
	log.Printf("creating limits for %d virtual keys", len(vks))
	config := configstoreTables.LimitFromV2(configstoreTables.V2LimitSource{
		Budgets: []configstoreTables.TableBudget{{MaxLimit: defaultBudgetMaxLimit, ResetDuration: defaultBudgetResetDuration}},
		RateLimit: &configstoreTables.TableRateLimit{
			TokenMaxLimit: &rl.tokenMaxLimit, TokenResetDuration: &rl.tokenResetDuration,
			RequestMaxLimit: &rl.requestMaxLimit, RequestResetDuration: &rl.requestResetDuration,
		},
	})
	created := 0
	for chunk := range slices.Chunk(vks, batch) {
		var limits []configstoreTables.TableLimit
		var windows []configstoreTables.TableLimitWindow
		for _, vk := range chunk {
			limit := configstoreTables.TableLimit{ID: uuid.NewString(), Scope: configstoreTables.ModelConfigScopeVirtualKey, ScopeID: &vk.ID,
				Model: configstoreTables.ModelConfigAllModels, CalendarAligned: vk.CalendarAligned, CreatedAt: now, UpdatedAt: now}
			limits = append(limits, limit)
			for _, w := range config.Windows {
				windows = append(windows, configstoreTables.TableLimitWindow{ID: uuid.NewString(), LimitID: limit.ID, ResetPeriod: w.Reset,
					MaxCost: w.Cost, MaxTokens: w.Tokens, MaxRequests: w.Requests, CreatedAt: now})
			}
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.CreateInBatches(limits, len(limits)).Error; err != nil {
				return fmt.Errorf("insert limit batch: %w", err)
			}
			if err := tx.CreateInBatches(windows, len(windows)).Error; err != nil {
				return fmt.Errorf("insert limit window batch: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
		created += len(chunk)
		log.Printf("gave limits to %d/%d virtual keys", created, len(vks))
	}
	return nil
}

// main parses flags and runs the virtual-key seeder.
func main() {
	configPath := flag.String("config", "", "path to Bifrost config.json (provides encryption_key and postgres DSN)")
	count := flag.Int("count", 100000, "number of virtual keys to generate")
	batch := flag.Int("batch", 1000, "insert batch size")
	prefix := flag.String("prefix", "loadtest-vk", "virtual key name prefix (names are <prefix>-<n>)")
	skipSeed := flag.Bool("skip-seed", false, "skip virtual key insertion; only give limits to existing keys matching -prefix")
	tokenLimit := flag.Int64("token-limit", 1000000, "per-key token rate limit max")
	tokenReset := flag.String("token-reset", "1m", "per-key token rate limit reset duration (e.g. 30s, 5m, 1h, 1d)")
	requestLimit := flag.Int64("request-limit", 10000, "per-key request rate limit max")
	requestReset := flag.String("request-reset", "1m", "per-key request rate limit reset duration (e.g. 30s, 5m, 1h, 1d)")
	flag.Parse()

	if *configPath == "" {
		log.Fatal("missing required -config flag")
	}
	if !*skipSeed && *count <= 0 {
		log.Fatal("-count must be positive")
	}
	if *batch <= 0 {
		log.Fatal("-batch must be positive")
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatal(err)
	}

	rl := rateLimitParams{
		tokenMaxLimit:        *tokenLimit,
		tokenResetDuration:   *tokenReset,
		requestMaxLimit:      *requestLimit,
		requestResetDuration: *requestReset,
	}

	start := time.Now()
	inserted, err := run(cfg, *count, *batch, *prefix, *skipSeed, rl)
	if err != nil {
		log.Fatalf("seed failed after %d rows: %v", inserted, err)
	}
	log.Printf("done: inserted %d encrypted virtual keys in %s", inserted, time.Since(start))
}
