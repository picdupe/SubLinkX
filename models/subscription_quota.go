package models

type QuotaSchedule struct {
	ExpiryDate string `json:"expiry_date"`
	ResetCycle string `json:"reset_cycle"`
	ResetDays  int    `json:"reset_days"`
}

type SubscriptionQuota struct {
	QuotaSchedule             `gorm:"embedded"`
	PanelExpiryManaged        bool   `json:"-"`
	DisableCursor             string `gorm:"not null;default:''" json:"-"`
	DisablePassFailed         bool   `gorm:"not null;default:false" json:"-"`
	ExpiryMaintenanceCursor   string `gorm:"not null;default:''" json:"-"`
	ExpiryMaintenanceDeadline int64  `gorm:"not null;default:0" json:"-"`
	ExpirySyncKey             string `gorm:"not null;default:''" json:"-"`
	ExpirySyncCursor          string `gorm:"not null;default:''" json:"-"`
	ExpirySyncPassFailed      bool   `gorm:"not null;default:false" json:"-"`
	ExpirySyncError           string `gorm:"not null;default:''" json:"-"`
	ExpiryBlocked             bool   `json:"expired"`
	NextResetDate             string `gorm:"not null;default:''" json:"-"`
	NextResetAt               int64  `json:"next_reset_at"`
	CycleUpload               int64  `json:"-"`
	CycleDownload             int64  `json:"-"`

	ActivationConfig   string `json:"-"`
	Recovering         bool   `gorm:"not null;default:false" json:"recovering"`
	TrafficUnavailable bool   `json:"traffic_unavailable"`
	Provisioning       bool   `json:"provisioning"`
	SubscriptionID     int    `gorm:"primaryKey;autoIncrement:false" json:"subscription_id"`
	TotalBytes         int64  `json:"total_bytes"`
	Exhausted          bool   `json:"exhausted"`
}

type SubscriptionClientBinding struct {
	ProvisionWritePending  bool   `gorm:"not null;default:false" json:"provision_write_pending"`
	ProvisionWriteAttempt  uint64 `gorm:"not null;default:0" json:"provision_write_attempt"`
	ProvisionWriteSentAt   int64  `gorm:"not null;default:0" json:"-"`
	EnableWritePending     bool   `gorm:"not null;default:false" json:"enable_write_pending"`
	EnableWriteValue       bool   `gorm:"not null;default:false" json:"-"`
	EnableWriteAttempt     uint64 `gorm:"not null;default:0" json:"enable_write_attempt"`
	EnableWriteSentAt      int64  `gorm:"not null;default:0" json:"-"`
	ConfigRevision         uint64 `gorm:"not null;default:0" json:"-"`
	RestartRevision        uint64 `gorm:"not null;default:0" json:"-"`
	ExpiryWritePending     bool   `gorm:"not null;default:false" json:"expiry_write_pending"`
	ExpiryWriteAttempt     uint64 `gorm:"not null;default:0" json:"expiry_write_attempt"`
	ExpiryWriteSentAt      int64  `gorm:"not null;default:0" json:"-"`
	ExpiryWriteValue       int64  `gorm:"not null;default:0" json:"-"`
	PendingEmail           string `json:"rename_target,omitempty"`
	RenameAttempt          uint64 `gorm:"not null;default:0" json:"rename_attempt"`
	RenameState            string `json:"rename_state,omitempty"`
	RenameError            string `json:"rename_error,omitempty"`
	RenameTrafficID        int    `json:"-"`
	RenameUpload           int64  `json:"-"`
	RenameDownload         int64  `json:"-"`
	RenameAllTime          int64  `json:"-"`
	ProvisionPending       bool   `gorm:"not null;default:false" json:"provision_pending"`
	TrafficFailures        int    `json:"traffic_failures"`
	RestartPending         bool   `json:"-"`
	RestartBatchID         uint   `gorm:"index" json:"-"`
	InboundID              int    `json:"inbound_id,omitempty"`
	RelayRouteID           uint   `gorm:"not null;default:0" json:"relay_route_id"`
	TrafficMultiplier      int    `gorm:"not null;default:1" json:"traffic_multiplier"`
	RateAccounting         bool   `gorm:"not null;default:false" json:"-"`
	RateStartUpload        int64  `gorm:"not null;default:0" json:"-"`
	RateStartDownload      int64  `gorm:"not null;default:0" json:"-"`
	RateSettledUpload      int64  `gorm:"not null;default:0" json:"-"`
	RateSettledDownload    int64  `gorm:"not null;default:0" json:"-"`
	SourceUUID             string `json:"source_uuid,omitempty"`
	UUID                   string `gorm:"primaryKey" json:"uuid"`
	SubscriptionID         int    `gorm:"index;not null" json:"-"`
	PanelURL               string `json:"panel_url"`
	Email                  string `json:"email"`
	Token                  string `json:"-"`
	Upload                 int64  `json:"upload"`
	Download               int64  `json:"download"`
	ClientCycleUpload      int64  `gorm:"not null;default:0" json:"-"`
	ClientCycleDownload    int64  `gorm:"not null;default:0" json:"-"`
	ClientCycleKnown       bool   `gorm:"not null;default:false" json:"-"`
	PanelSampleInitialized bool   `gorm:"not null;default:false" json:"-"`
	PanelAllTimeKnown      bool   `gorm:"not null;default:false" json:"-"`
	LastPanelUpload        int64  `gorm:"not null;default:0" json:"-"`
	LastPanelDownload      int64  `gorm:"not null;default:0" json:"-"`
	LastPanelAllTime       int64  `gorm:"not null;default:0" json:"-"`
	Total                  int64  `json:"total"`
	Expiry                 int64  `json:"expiry"`
	RuntimeBlocked         bool   `json:"-"`
	Blocked                bool   `json:"blocked"`
}

type XPanelRestartBatch struct {
	ConfirmationSource string `gorm:"not null;default:''"`
	Attempt            uint64
	SentAt             int64
	ID                 uint   `gorm:"primaryKey"`
	PanelURL           string `gorm:"uniqueIndex;not null"`
	State              string
}
