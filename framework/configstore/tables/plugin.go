package tables

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/encrypt"
	"gorm.io/gorm"
)

// TablePlugin represents a plugin configuration in the database

type TablePlugin struct {
	ID         uint      `gorm:"primaryKey;autoIncrement" json:"id"`
	Name       string    `gorm:"type:varchar(255);uniqueIndex;not null" json:"name"`
	Enabled    bool      `json:"enabled"`
	Path       *string   `json:"path,omitempty"`
	ConfigJSON string    `gorm:"type:text" json:"-"` // JSON serialized plugin.Config
	CreatedAt  time.Time `gorm:"index;not null" json:"created_at"`
	// Version no longer drives plugin replacement, but it still participates in
	// ConfigHash, so existing rows keep the hash the config_hash migration wrote.
	Version   int16     `gorm:"not null;default:1" json:"version"`
	UpdatedAt time.Time `gorm:"index;not null" json:"updated_at"`
	IsCustom  bool      `gorm:"not null;default:false" json:"isCustom"`

	Placement *schemas.PluginPlacement `gorm:"column:placement;type:varchar(20);null" json:"placement,omitempty"`
	Order     *int                     `gorm:"column:exec_order;type:int;null" json:"order,omitempty"`

	// Config hash is used to detect the changes synced from config.json file
	// Every time we sync the config.json file, we will update the config hash
	ConfigHash string `gorm:"type:varchar(255);null" json:"config_hash"`

	EncryptionStatus string `gorm:"type:varchar(20);default:'plain_text'" json:"-"`

	Type               *schemas.CustomPluginType `gorm:"column:type;type:varchar(20);null" json:"type,omitempty"`
	SourceStored       *string                   `gorm:"column:source;type:text;null" json:"-"` // Source as stored, encrypted with the config
	SHA256             *string                   `gorm:"column:sha256;type:varchar(64);null" json:"sha256,omitempty"`
	StarlarkLimitsJSON *string                   `gorm:"column:starlark_limits_json;type:text;null" json:"-"`

	// Virtual fields for runtime use (not stored in DB)
	Config         any                           `gorm:"-" json:"config,omitempty"`
	Source         *string                       `gorm:"-" json:"source,omitempty"` // a Starlark script, inline
	StarlarkLimits *schemas.StarlarkPluginLimits `gorm:"-" json:"starlark_limits,omitempty"`
}

// TableName sets the table name for each model
func (TablePlugin) TableName() string { return "config_plugins" }

// BeforeSave is a GORM hook that serializes the plugin Config into a JSON column and
// encrypts it before writing to the database. Empty configs ("{}") are not encrypted.
func (p *TablePlugin) BeforeSave(tx *gorm.DB) error {
	if p.Config != nil {
		data, err := json.Marshal(p.Config)
		if err != nil {
			return err
		}
		p.ConfigJSON = string(data)
	} else {
		p.ConfigJSON = "{}"
	}

	p.StarlarkLimitsJSON = nil
	if p.StarlarkLimits != nil {
		data, err := json.Marshal(p.StarlarkLimits)
		if err != nil {
			return err
		}
		limits := string(data)
		p.StarlarkLimitsJSON = &limits
	}

	// Encrypt config after serialization, and a Starlark script with it: an inline script can
	// hold anything its author typed. Empty configs ("{}") are not encrypted.
	if encrypt.IsEnabled() && p.ConfigJSON != "" && p.ConfigJSON != "{}" {
		encrypted, err := encrypt.Encrypt(p.ConfigJSON)
		if err != nil {
			return fmt.Errorf("failed to encrypt plugin config: %w", err)
		}
		p.ConfigJSON = encrypted
		p.EncryptionStatus = EncryptionStatusEncrypted
	}
	p.SourceStored = p.Source
	if p.Source != nil && *p.Source != "" && encrypt.IsEnabled() {
		encrypted, err := encrypt.Encrypt(*p.Source)
		if err != nil {
			return fmt.Errorf("failed to encrypt plugin source: %w", err)
		}
		p.SourceStored = &encrypted
		p.EncryptionStatus = EncryptionStatusEncrypted
	}

	return nil
}

// AfterFind is a GORM hook that decrypts the plugin config JSON (if encrypted) and
// deserializes it back into the runtime Config field after reading from the database.
func (p *TablePlugin) AfterFind(tx *gorm.DB) error {
	p.Source = p.SourceStored
	switch p.EncryptionStatus {
	case EncryptionStatusEncrypted:
		// An encrypted row may still hold an empty config ("{}") in the clear when only its
		// source was encrypted; ciphertext is never "{}".
		if p.ConfigJSON != "" && p.ConfigJSON != "{}" {
			decrypted, err := encrypt.Decrypt(p.ConfigJSON)
			if err != nil {
				return fmt.Errorf("failed to decrypt plugin config: %w", err)
			}
			p.ConfigJSON = decrypted
		}
		if p.SourceStored != nil && *p.SourceStored != "" {
			decrypted, err := encrypt.Decrypt(*p.SourceStored)
			if err != nil {
				return fmt.Errorf("failed to decrypt plugin source: %w", err)
			}
			p.Source = &decrypted
		}
	}
	p.StarlarkLimits = nil
	if p.StarlarkLimitsJSON != nil && *p.StarlarkLimitsJSON != "" {
		limits := &schemas.StarlarkPluginLimits{}
		if err := json.Unmarshal([]byte(*p.StarlarkLimitsJSON), limits); err != nil {
			return fmt.Errorf("failed to decode plugin starlark limits: %w", err)
		}
		p.StarlarkLimits = limits
	}
	if p.ConfigJSON != "" {
		if err := json.Unmarshal([]byte(p.ConfigJSON), &p.Config); err != nil {
			return err
		}
	} else {
		p.Config = nil
	}

	return nil
}
