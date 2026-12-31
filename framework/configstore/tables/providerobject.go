package tables

import "time"

// Provider object kinds: the families of provider-side objects whose creating
// virtual key is recorded so later requests can be bound to it.
const (
	ProviderObjectKindBatch         = "batch"
	ProviderObjectKindVideo         = "video"
	ProviderObjectKindFile          = "file"
	ProviderObjectKindContainer     = "container"
	ProviderObjectKindCachedContent = "cached_content"
	ProviderObjectKindContainerFile = "container_file"
	ProviderObjectKindLiveSession   = "live_session"
	ProviderObjectKindVoice         = "voice"
	// ProviderObjectKindResponse is a stored Responses API response, addressed by its id on the
	// retrieve, delete, cancel and input_items requests and by previous_response_id.
	ProviderObjectKindResponse = "response"
)

// TableProviderObject records which virtual key created a provider-side object.
//
// Objects such as files, videos, containers, cached contents and stored responses are created
// through the operator's provider key, which every virtual key allowed on the
// provider shares, and are afterwards addressed by their provider-side id alone.
// This row is the only place the gateway remembers who created one. It is written
// once, when the create response comes back, and removed when the object is
// deleted through the gateway. Batches and videos also have a TableProviderJob
// row for accounting; this table is the ownership record for every kind.
type TableProviderObject struct {
	ID           string `gorm:"primaryKey;type:varchar(768)" json:"id"`
	Kind         string `gorm:"type:varchar(50);not null;index:idx_provider_objects_kind_provider,priority:1" json:"kind"`
	Provider     string `gorm:"type:varchar(255);not null;index:idx_provider_objects_kind_provider,priority:2" json:"provider"`
	ObjectID     string `gorm:"type:varchar(512);not null" json:"object_id"`
	VirtualKeyID string `gorm:"type:varchar(255);not null;index:idx_provider_objects_virtual_key_id" json:"virtual_key_id"`
	// LiveRoute stores only the routing metadata needed to admit a stored Live fork.
	// It does not contain conversation content or provider credentials.
	LiveRoute string `gorm:"type:text" json:"-"`
	// VoiceMetadata contains the saved voice name, design prompt and provider key ID,
	// not audio samples, consent recordings or credentials.
	// 中文：只保存音色描述、名称及上游 key ID，不存音频或密钥。
	VoiceMetadata string    `gorm:"type:text" json:"-"`
	CreatedAt     time.Time `gorm:"not null" json:"created_at"`
}

// TableName returns the backing table name.
func (TableProviderObject) TableName() string {
	return "provider_objects"
}

// ProviderObjectID builds the stable primary key for a provider object from its
// kind, provider and provider-side id.
func ProviderObjectID(kind, provider, objectID string) string {
	return kind + ":" + provider + ":" + objectID
}
