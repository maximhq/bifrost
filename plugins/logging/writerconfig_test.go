package logging

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/framework/logstore"
)

// validWriterConfig returns a WriterConfig that passes validation, so each test
// case below can vary exactly one field and attribute the failure to it.
func validWriterConfig() logstore.WriterConfig {
	return logstore.WriterConfig{
		MaxBatchSize:             10,
		BatchInterval:            "5s",
		MaxBatchBytes:            1024,
		WriteQueueCapacity:       100,
		DeferredUsageConcurrency: 2,
		WriteQueueMaxBytes:       logstore.DefaultWriterQueueMaxBytes,
	}
}

// WriteQueueCapacity and DeferredUsageConcurrency are used directly as make()
// sizes in Init, so validation has to reject out-of-range values before the
// allocation rather than let a bad config.json take the process down at boot.
func TestValidateWriterConfigBounds(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*logstore.WriterConfig)
		wantErr string
	}{
		{
			name:   "valid config passes",
			mutate: func(c *logstore.WriterConfig) {},
		},
		{
			name:    "write queue capacity above the cap is rejected",
			mutate:  func(c *logstore.WriterConfig) { c.WriteQueueCapacity = maxWriterQueueCapacity + 1 },
			wantErr: "write_queue_capacity must be at most",
		},
		{
			name:    "write queue capacity at the cap is accepted",
			mutate:  func(c *logstore.WriterConfig) { c.WriteQueueCapacity = maxWriterQueueCapacity },
			wantErr: "",
		},
		{
			name: "deferred usage concurrency above the cap is rejected",
			mutate: func(c *logstore.WriterConfig) {
				c.DeferredUsageConcurrency = maxWriterDeferredUsageConcurrency + 1
			},
			wantErr: "deferred_usage_concurrency must be at most",
		},
		{
			name: "deferred usage concurrency at the cap is accepted",
			mutate: func(c *logstore.WriterConfig) {
				c.DeferredUsageConcurrency = maxWriterDeferredUsageConcurrency
			},
			wantErr: "",
		},
		{
			// The overflow shape the allocation-size alert is about: a value this
			// large would ask make() for terabytes of channel buffer.
			name:    "absurd write queue capacity is rejected, not allocated",
			mutate:  func(c *logstore.WriterConfig) { c.WriteQueueCapacity = 1 << 40 },
			wantErr: "write_queue_capacity must be at most",
		},
		{
			name:    "zero write queue capacity is still rejected",
			mutate:  func(c *logstore.WriterConfig) { c.WriteQueueCapacity = 0 },
			wantErr: "write_queue_capacity must be greater than 0",
		},
		{
			name:    "negative deferred usage concurrency is still rejected",
			mutate:  func(c *logstore.WriterConfig) { c.DeferredUsageConcurrency = -1 },
			wantErr: "deferred_usage_concurrency must be greater than 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validWriterConfig()
			tt.mutate(&cfg)
			err := validateWriterConfig(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateWriterConfig() error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateWriterConfig() = nil, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateWriterConfig() error = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// TestWriterConfigWithoutNewKeysStillLoads guards existing config files: a
// writer block that sets only today's keys, or none, unmarshals, takes the
// defaults for the rest and validates.
func TestWriterConfigWithoutNewKeysStillLoads(t *testing.T) {
	for _, raw := range []string{`{}`, `{"write_queue_capacity": 2000}`, `{"max_batch_size": 500, "batch_interval": "2s", "max_batch_bytes": 1048576, "write_queue_capacity": 2000, "deferred_usage_concurrency": 3}`} {
		var cfg logstore.WriterConfig
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatalf("unmarshal %s: %v", raw, err)
		}
		if err := validateWriterConfig(cfg.WithDefaults()); err != nil {
			t.Fatalf("writer %s with defaults: validateWriterConfig() error = %v", raw, err)
		}
	}
}

// TestWriteQueueMaxBytesDefaultsAndBounds: the limit defaults to 256 MiB and
// validation accepts 1 MiB to 64 GiB.
func TestWriteQueueMaxBytesDefaultsAndBounds(t *testing.T) {
	if got := (&logstore.WriterConfig{}).WithDefaults().WriteQueueMaxBytes; got != 256<<20 || logstore.DefaultWriterQueueMaxBytes != 256<<20 {
		t.Fatalf("default write_queue_max_bytes = %d, want %d", got, 256<<20)
	}
	for value, ok := range map[int64]bool{
		minWriterQueueMaxBytes - 1: false, minWriterQueueMaxBytes: true, 256 << 20: true,
		maxWriterQueueMaxBytes: true, maxWriterQueueMaxBytes + 1: false, -1: false,
	} {
		cfg := validWriterConfig()
		cfg.WriteQueueMaxBytes = value
		if err := validateWriterConfig(cfg); (err == nil) != ok {
			t.Errorf("write_queue_max_bytes = %d: validateWriterConfig() error = %v, want ok=%v", value, err, ok)
		}
	}
	if minWriterQueueMaxBytes != 1<<20 || maxWriterQueueMaxBytes != 64<<30 {
		t.Fatalf("bounds = [%d, %d], want [1 MiB, 64 GiB]", minWriterQueueMaxBytes, maxWriterQueueMaxBytes)
	}
}
