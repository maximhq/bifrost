package tables

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Entity type attachments: what a type's records contain.
const (
	// EntityAttachmentUsers means people are added to the type's records directly.
	EntityAttachmentUsers = "users"
	// EntityAttachmentEntities means the type's records contain records of its member types.
	EntityAttachmentEntities = "entities"
)

// Built-in entity type slugs every build seeds.
const (
	EntityTypeTeam     = "team"
	EntityTypeCustomer = "customer"
)

// EntityLinkSourceConfig marks a link config.json declares, which goes once the file stops declaring it.
const EntityLinkSourceConfig = "config_json"

// EntityLinkSourceManual marks a link an admin made, through the API or the dashboard,
// or that the cutover carried over from one. Link sources use the same values as membership sources,
// so a link identity sync creates later carries that sync's source instead.
const EntityLinkSourceManual = "manual"

// entityTypeSlugPattern is what an entity type slug may look like: it is used in permit and holder
// kinds, so it is kept to identifier characters.
var entityTypeSlugPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// reservedEntityTypeSlugs are slugs an entity type may not take, because they already name another
// kind of holder or permit.
var reservedEntityTypeSlugs = []string{
	"user", "users", "virtual_key", "vk", "project", "access_profile", "provider", "provider_config",
	"model", "model_config", "global", "entity", "none",
}

// ValidateEntityTypeSlug reports why a slug cannot name an entity type, or nil.
func ValidateEntityTypeSlug(slug string) error {
	if !entityTypeSlugPattern.MatchString(slug) {
		return fmt.Errorf("entity type slug %q must start with a lowercase letter and use only lowercase letters, digits and underscores, up to 32 characters", slug)
	}
	if slices.Contains(reservedEntityTypeSlugs, slug) || strings.HasSuffix(slug, "_access_profile") ||
		strings.HasSuffix(slug, "_provider_config") || strings.HasSuffix(slug, "_model_config") {
		return fmt.Errorf("entity type slug %q is reserved", slug)
	}
	return nil
}

// IsEntityOwnerType reports whether the type half of an owner pair names an entity type, rather than a
// user, key, provider, project or another holder whose own row links its limits.
func IsEntityOwnerType(ownerType string) bool { return ValidateEntityTypeSlug(ownerType) == nil }

// RateLimitCopyID names the copy of a rate limit a record gets when several holders named the same one.
// It is the same on every run, so the cutover and config.json agree on the row.
func RateLimitCopyID(rateLimitID, entityType, entityID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(rateLimitID+"\x00"+entityType+"\x00"+entityID)).String()
}

// TableEntityType is one kind of group in the organization, such as Team or Customer, and what its
// records contain.
type TableEntityType struct {
	Slug       string `gorm:"primaryKey;type:varchar(32)" json:"slug"`
	Name       string `gorm:"type:varchar(255);not null" json:"name"`
	Icon       string `gorm:"type:varchar(64)" json:"icon,omitempty"`
	Attachment string `gorm:"type:varchar(16);not null" json:"attachment"`

	MemberTypes       *string  `gorm:"type:text" json:"-"`
	ParsedMemberTypes []string `gorm:"-" json:"member_types"`

	BuiltIn      bool   `gorm:"not null;default:false" json:"built_in"`
	DisplayOrder int    `gorm:"not null;default:0" json:"display_order"`
	ConfigHash   string `gorm:"type:varchar(255);null" json:"config_hash,omitempty"`

	CreatedAt time.Time `gorm:"not null" json:"created_at"`
	UpdatedAt time.Time `gorm:"not null" json:"updated_at"`
}

// TableName sets the table name.
func (TableEntityType) TableName() string { return "governance_entity_types" }

// BeforeSave validates the type and serializes its member types.
func (t *TableEntityType) BeforeSave(tx *gorm.DB) error {
	if err := ValidateEntityTypeSlug(t.Slug); err != nil {
		return err
	}
	switch t.Attachment {
	case EntityAttachmentUsers:
		if len(t.ParsedMemberTypes) > 0 {
			return fmt.Errorf("entity type %q is attached to users, so it cannot contain other types", t.Slug)
		}
	case EntityAttachmentEntities:
		if len(t.ParsedMemberTypes) == 0 {
			return fmt.Errorf("entity type %q is attached to entities but names no member type", t.Slug)
		}
	default:
		return fmt.Errorf("entity type %q has unknown attachment %q", t.Slug, t.Attachment)
	}
	data, err := json.Marshal(t.ParsedMemberTypes)
	if err != nil {
		return err
	}
	t.MemberTypes = new(string(data))
	return nil
}

// AfterFind deserializes member types.
func (t *TableEntityType) AfterFind(tx *gorm.DB) error {
	t.ParsedMemberTypes = nil
	if t.MemberTypes != nil && *t.MemberTypes != "" && *t.MemberTypes != "null" {
		return json.Unmarshal([]byte(*t.MemberTypes), &t.ParsedMemberTypes)
	}
	return nil
}

// TableEntity is one record of an entity type, such as the Payments team. A record is identified by
// its type and id together: ids are only unique within a type.
type TableEntity struct {
	EntityType string  `gorm:"primaryKey;type:varchar(32);uniqueIndex:idx_entity_type_name,priority:1;uniqueIndex:idx_entity_type_source,priority:1;index:idx_entity_type_created,priority:1" json:"entity_type"`
	ID         string  `gorm:"primaryKey;type:varchar(255);index:idx_entity_type_created,priority:3" json:"id"`
	Name       string  `gorm:"type:varchar(255);not null;uniqueIndex:idx_entity_type_name,priority:2" json:"name"`
	SourceID   *string `gorm:"type:varchar(255);uniqueIndex:idx_entity_type_source,priority:2" json:"source_id,omitempty"`

	CalendarAligned bool `gorm:"default:false" json:"calendar_aligned"`
	// DisableContentLogging is the record's own say on whether request and response content is
	// persisted for its traffic: nil inherits, true forces content off, false forces it on. Only records
	// of types that hold people have one. No gorm default, which would collapse "inherit" into "false"
	// on insert.
	DisableContentLogging *bool `gorm:"type:boolean" json:"disable_content_logging,omitempty"`

	Profile       *string        `gorm:"type:text" json:"-"`
	ParsedProfile map[string]any `gorm:"-" json:"profile,omitempty"`
	Config        *string        `gorm:"type:text" json:"-"`
	ParsedConfig  map[string]any `gorm:"-" json:"config,omitempty"`
	Claims        *string        `gorm:"type:text" json:"-"`
	ParsedClaims  map[string]any `gorm:"-" json:"claims,omitempty"`

	CreatedByUserID *string `gorm:"type:varchar(255);index" json:"created_by_user_id,omitempty"`
	ConfigHash      string  `gorm:"type:varchar(255);null" json:"config_hash,omitempty"`

	CreatedAt time.Time `gorm:"not null;index:idx_entity_type_created,priority:2" json:"created_at"`
	UpdatedAt time.Time `gorm:"not null" json:"updated_at"`

	// Loaded alongside the record, never stored on its row: the budgets and rate limit the record
	// holds (named by their owner pair), and counts for list views.
	Budgets         []TableBudget   `gorm:"-" json:"budgets,omitempty"`
	RateLimit       *TableRateLimit `gorm:"-" json:"rate_limit,omitempty"`
	VirtualKeyCount int64           `gorm:"-" json:"virtual_key_count"`
	MemberCount     int64           `gorm:"-" json:"member_count"`
}

// TableName sets the table name.
func (TableEntity) TableName() string { return "governance_entities" }

// RateLimitID returns the id of the record's rate limit, or nil when it holds none.
func (e *TableEntity) RateLimitID() *string {
	if e == nil || e.RateLimit == nil {
		return nil
	}
	return &e.RateLimit.ID
}

// Ref names the record as an owner pair names it.
func (e *TableEntity) Ref() (string, string) { return e.EntityType, e.ID }

// BeforeSave trims the source id and serializes the JSON fields, as teams do.
func (e *TableEntity) BeforeSave(tx *gorm.DB) error {
	if e.SourceID != nil {
		v := strings.TrimSpace(*e.SourceID)
		if v == "" {
			e.SourceID = nil
		} else {
			*e.SourceID = v
		}
	}
	var err error
	if e.Profile, err = marshalOptionalJSON(e.ParsedProfile); err != nil {
		return err
	}
	if e.Config, err = marshalOptionalJSON(e.ParsedConfig); err != nil {
		return err
	}
	e.Claims, err = marshalOptionalJSON(e.ParsedClaims)
	return err
}

// AfterFind deserializes the JSON fields.
func (e *TableEntity) AfterFind(tx *gorm.DB) error {
	for _, field := range []struct {
		raw    *string
		parsed *map[string]any
	}{{e.Profile, &e.ParsedProfile}, {e.Config, &e.ParsedConfig}, {e.Claims, &e.ParsedClaims}} {
		if field.raw != nil && *field.raw != "" {
			if err := json.Unmarshal([]byte(*field.raw), field.parsed); err != nil {
				return err
			}
		}
	}
	return nil
}

// marshalOptionalJSON returns a map as JSON text, or nil for a nil map.
func marshalOptionalJSON(m map[string]any) (*string, error) {
	if m == nil {
		return nil, nil
	}
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return new(string(data)), nil
}

// TableEntityLink places a child record inside a parent record. Everyone in the child is in the
// parent. Primary marks the one parent of its type that single-value attribution uses.
type TableEntityLink struct {
	ID         uint   `gorm:"primaryKey;autoIncrement" json:"id"`
	ChildType  string `gorm:"type:varchar(32);not null;uniqueIndex:idx_entity_link,priority:1" json:"child_type"`
	ChildID    string `gorm:"type:varchar(255);not null;uniqueIndex:idx_entity_link,priority:2" json:"child_id"`
	ParentType string `gorm:"type:varchar(32);not null;uniqueIndex:idx_entity_link,priority:3;index:idx_entity_link_parent,priority:1" json:"parent_type"`
	ParentID   string `gorm:"type:varchar(255);not null;uniqueIndex:idx_entity_link,priority:4;index:idx_entity_link_parent,priority:2" json:"parent_id"`
	IsPrimary  bool   `gorm:"not null;default:false" json:"is_primary"`
	Source     string `gorm:"type:varchar(32);not null" json:"source"`

	CreatedByUserID *string   `gorm:"type:varchar(255)" json:"created_by_user_id,omitempty"`
	CreatedAt       time.Time `gorm:"not null" json:"created_at"`
}

// TableName sets the table name.
func (TableEntityLink) TableName() string { return "governance_entity_links" }

// builtInEntityTypes are the types every build ships with: teams, which take people, and customers,
// which contain teams.
func builtInEntityTypes() []TableEntityType {
	return []TableEntityType{
		{Slug: EntityTypeTeam, Name: "Team", Icon: "building", Attachment: EntityAttachmentUsers, BuiltIn: true, DisplayOrder: 0},
		{Slug: EntityTypeCustomer, Name: "Customer", Icon: "wallet-cards", Attachment: EntityAttachmentEntities, ParsedMemberTypes: []string{EntityTypeTeam}, BuiltIn: true, DisplayOrder: 100},
	}
}

// EnsureBuiltInEntityTypes registers the named built-in types that are missing. Built-ins can be
// deleted; a config that declares their records brings them back. When both exist, customers contain
// teams again.
func EnsureBuiltInEntityTypes(tx *gorm.DB, slugs ...string) error {
	for _, seed := range builtInEntityTypes() {
		if !slices.Contains(slugs, seed.Slug) {
			continue
		}
		var count int64
		if err := tx.Model(&TableEntityType{}).Where("slug = ?", seed.Slug).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			continue
		}
		row := seed
		row.CreatedAt, row.UpdatedAt = time.Now(), time.Now()
		if err := tx.Create(&row).Error; err != nil {
			return fmt.Errorf("register entity type %s: %w", seed.Slug, err)
		}
	}
	var customer TableEntityType
	err := tx.Where("slug = ?", EntityTypeCustomer).Limit(1).Find(&customer).Error
	if err != nil || customer.Slug == "" || slices.Contains(customer.ParsedMemberTypes, EntityTypeTeam) {
		return err
	}
	var teams int64
	if err := tx.Model(&TableEntityType{}).Where("slug = ?", EntityTypeTeam).Count(&teams).Error; err != nil || teams == 0 {
		return err
	}
	customer.ParsedMemberTypes = append(customer.ParsedMemberTypes, EntityTypeTeam)
	return tx.Save(&customer).Error
}
