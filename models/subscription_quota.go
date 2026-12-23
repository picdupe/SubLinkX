package models

type SubscriptionQuota struct {
	ActivationConfig   string `json:"-"`
	Recovering         bool   `gorm:"not null;default:false" json:"recovering"`
	TrafficUnavailable bool   `json:"traffic_unavailable"`
	Provisioning       bool   `json:"provisioning"`
	SubscriptionID     int    `gorm:"primaryKey;autoIncrement:false" json:"subscription_id"`
	TotalBytes         int64  `json:"total_bytes"`
	Exhausted          bool   `json:"exhausted"`
}

type SubscriptionClientBinding struct {
	PendingEmail      string `json:"rename_target,omitempty"`
	RenameAttempt     uint64 `gorm:"not null;default:0" json:"rename_attempt"`
	RenameState       string `json:"rename_state,omitempty"`
	RenameError       string `json:"rename_error,omitempty"`
	RenameTrafficID   int    `json:"-"`
	RenameUpload      int64  `json:"-"`
	RenameDownload    int64  `json:"-"`
	RenameAllTime     int64  `json:"-"`
	ProvisionPending  bool   `gorm:"not null;default:false" json:"provision_pending"`
	TrafficFailures   int    `json:"traffic_failures"`
	RestartPending    bool   `json:"-"`
	RestartBatchID    uint   `gorm:"index" json:"-"`
	InboundID         int    `json:"inbound_id,omitempty"`
	RelayRouteID      uint   `gorm:"not null;default:0" json:"relay_route_id"`
	TrafficMultiplier int    `gorm:"not null;default:1" json:"traffic_multiplier"`
	SourceUUID        string `json:"source_uuid,omitempty"`
	UUID              string `gorm:"primaryKey" json:"uuid"`
	SubscriptionID    int    `gorm:"index;not null" json:"-"`
	PanelURL          string `json:"panel_url"`
	Email             string `json:"email"`
	Token             string `json:"-"`
	Upload            int64  `json:"upload"`
	Download          int64  `json:"download"`
	Total             int64  `json:"total"`
	Expiry            int64  `json:"expiry"`
	RuntimeBlocked    bool   `json:"-"`
	Blocked           bool   `json:"blocked"`
}

type XPanelRestartBatch struct {
	Attempt  uint64
	SentAt   int64
	ID       uint   `gorm:"primaryKey"`
	PanelURL string `gorm:"uniqueIndex;not null"`
	State    string
}
