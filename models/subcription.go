package models

import (
	"encoding/json"
	"errors"
	// 用于将配置解析为结构体
	"strings" // 用于处理逗号分隔的字符串

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Subcription 结构体
type Subcription struct {
	gorm.Model
	ID                    int
	Name                  string
	CreationDigest        string       `gorm:"size:64" json:"-"`
	CreationKey           *string      `gorm:"size:32;uniqueIndex" json:"-"`
	AccessTokenHash       string       `gorm:"size:64;not null;default:''" json:"-"`
	AccessTokenCiphertext string       `gorm:"type:text" json:"-"`
	Config                string       `gorm:"type:text"` // Config 存储为 JSON 字符串
	NodeOrder             string       `gorm:"type:text"`
	RelayOrder            string       `gorm:"type:text" json:"-"`
	Nodes                 []Node       `gorm:"many2many:subcription_nodes;"`
	RelayRoutes           []RelayRoute `gorm:"many2many:subcription_relay_routes;" json:"RelayRoutes,omitempty"`
	SubLogs               []SubLogs    `gorm:"foreignKey:SubcriptionID;"`
}

// Config 结构体，用于解析 Subcription.Config 字段的 JSON 内容
// 命名为 SubscriptionConfig 以避免与其他可能的 Config 冲突
type SubscriptionConfig struct { // <--- 这里重命名了
	Clash string `json:"clash"`
	Surge string `json:"surge"`
	UDP   bool   `json:"udp"`
	Cert  bool   `json:"cert"`
}

// Add 添加订阅
func (sub *Subcription) Add() error {
	return sub.AddWithQuota(nil, nil)
}

func (sub *Subcription) AddWithQuota(quota *SubscriptionQuota, clients []SubscriptionClientBinding) error {
	sub.NodeOrder = encodeNodeOrder(sub.Nodes)
	sub.RelayOrder = encodeRelayOrder(sub.RelayRoutes)

	return DB.Transaction(func(tx *gorm.DB) error {
		if sub.CreationKey != nil {
			result := tx.Model(&SubscriptionCreation{}).
				Where("creation_key = ? AND digest = ? AND cancelled = ? AND finalized = ?", *sub.CreationKey, sub.CreationDigest, false, false).
				Update("finalized", true)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrSubscriptionCreationUnavailable
			}
		}
		if err := tx.Create(sub).Error; err != nil {
			return err
		}
		if err := tx.Model(sub).Association("Nodes").Append(sub.Nodes); err != nil {
			return err
		}
		if len(sub.RelayRoutes) > 0 {
			if err := tx.Model(sub).Association("RelayRoutes").Append(sub.RelayRoutes); err != nil {
				return err
			}
		}
		if quota != nil {
			quota.SubscriptionID = sub.ID
			if err := tx.Create(quota).Error; err != nil {
				return err
			}
			for i := range clients {
				clients[i].SubscriptionID = sub.ID
			}
			if len(clients) > 0 {
				return tx.Create(&clients).Error
			}
		}
		return nil
	})
}

var ErrSubscriptionActivationPending = errors.New("Subscription usage activation is already pending")

// Update 更新订阅
func (sub *Subcription) Update(NewName *Subcription, clients []SubscriptionClientBinding, activationConfig string) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var existingSub Subcription
		if err := tx.Where("id = ? or name = ?", sub.ID, sub.Name).First(&existingSub).Error; err != nil {
			return err
		}
		if activationConfig != "" {
			quota := SubscriptionQuota{SubscriptionID: existingSub.ID, ActivationConfig: activationConfig}
			stage := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "subscription_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"activation_config"}),
				Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "COALESCE(activation_config, '') = ''"}}},
			}).Create(&quota)
			if stage.Error != nil {
				return stage.Error
			}
			if stage.RowsAffected != 1 {
				return ErrSubscriptionActivationPending
			}
		} else if err := ApplySubscriptionConfig(tx, &existingSub, NewName); err != nil {
			return err
		}
		return SavePendingSubscriptionBindings(tx, existingSub.ID, clients)
	})
}

func ApplySubscriptionConfig(tx *gorm.DB, current, updated *Subcription) error {
	current.Name = updated.Name
	current.Config = updated.Config
	current.NodeOrder = encodeNodeOrder(updated.Nodes)
	current.RelayOrder = encodeRelayOrder(updated.RelayRoutes)
	if err := tx.Save(current).Error; err != nil {
		return err
	}
	if err := tx.Model(current).Association("Nodes").Replace(updated.Nodes); err != nil {
		return err
	}
	if err := tx.Model(current).Association("RelayRoutes").Replace(updated.RelayRoutes); err != nil {
		return err
	}
	return nil
}

func SavePendingSubscriptionBindings(tx *gorm.DB, id int, clients []SubscriptionClientBinding) error {
	for _, client := range clients {
		client.SubscriptionID = id
		client.ProvisionPending = true
		if err := tx.Where("subscription_id = ? AND source_uuid = ? AND relay_route_id = ?", id, client.SourceUUID, client.RelayRouteID).
			Attrs(client).FirstOrCreate(&SubscriptionClientBinding{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// Find 查找订阅 (通常用于获取单个订阅的详细信息，包括其关联节点和日志)
func (sub *Subcription) Find() error {
	// 使用 Preload 加载 Nodes 和 SubLogs 关联数据
	if err := DB.Preload("Nodes").Preload("RelayRoutes").Preload("SubLogs").Where("id = ? or name = ?", sub.ID, sub.Name).First(sub).Error; err != nil {
		return err
	}
	sub.OrderNodes()
	sub.OrderRelayRoutes()
	return nil
}

// List 订阅列表 (返回所有订阅，并加载其关联节点和日志，按指定顺序)
func (sub *Subcription) List() ([]Subcription, error) {
	var subs []Subcription
	err := DB.Preload("Nodes").Preload("RelayRoutes").Preload("SubLogs").Find(&subs).Error // 预加载所有关联
	if err != nil {
		return nil, err
	}

	for i := range subs {
		subs[i].OrderNodes()
		subs[i].OrderRelayRoutes()
	}
	return subs, nil
}

func encodeRelayOrder(routes []RelayRoute) string {
	ids := make([]uint, len(routes))
	for i, route := range routes {
		ids[i] = route.ID
	}
	data, _ := json.Marshal(ids)
	return string(data)
}

func (sub *Subcription) OrderRelayRoutes() {
	var ids []uint
	if sub.RelayOrder == "" || json.Unmarshal([]byte(sub.RelayOrder), &ids) != nil {
		return
	}
	byID := make(map[uint]RelayRoute, len(sub.RelayRoutes))
	for _, route := range sub.RelayRoutes {
		byID[route.ID] = route
	}
	ordered := make([]RelayRoute, 0, len(sub.RelayRoutes))
	for _, id := range ids {
		if route, ok := byID[id]; ok {
			ordered = append(ordered, route)
			delete(byID, id)
		}
	}
	for _, route := range sub.RelayRoutes {
		if _, ok := byID[route.ID]; ok {
			ordered = append(ordered, route)
		}
	}
	sub.RelayRoutes = ordered
}

const nodeOrderIDPrefix = "ids:"

func encodeNodeOrder(nodes []Node) string {
	ids := make([]int, len(nodes))
	for i, node := range nodes {
		ids[i] = node.ID
	}
	data, _ := json.Marshal(ids)
	return nodeOrderIDPrefix + string(data)
}

func (sub *Subcription) OrderNodes() {
	if sub.NodeOrder == "" || len(sub.Nodes) == 0 {
		return
	}
	ordered := make([]Node, 0, len(sub.Nodes))
	included := make(map[int]bool, len(sub.Nodes))
	appendNode := func(node Node) {
		if !included[node.ID] {
			included[node.ID] = true
			ordered = append(ordered, node)
		}
	}
	var ids []int
	if encoded, ok := strings.CutPrefix(sub.NodeOrder, nodeOrderIDPrefix); ok && json.Unmarshal([]byte(encoded), &ids) == nil && ids != nil {
		byID := make(map[int]Node, len(sub.Nodes))
		for _, node := range sub.Nodes {
			byID[node.ID] = node
		}
		for _, id := range ids {
			if node, exists := byID[id]; exists {
				appendNode(node)
			}
		}
	} else {
		// Legacy orders joined names with commas without escaping them.
		// Prefer the longest matching associated name when decoding.
		remaining := sub.NodeOrder
		for remaining != "" {
			best := ""
			for _, node := range sub.Nodes {
				name := strings.TrimSpace(node.Name)
				if len(name) > len(best) && (remaining == name || strings.HasPrefix(remaining, name+",")) {
					best = name
				}
			}
			if best == "" {
				_, rest, found := strings.Cut(remaining, ",")
				if !found {
					break
				}
				remaining = strings.TrimSpace(rest)
				continue
			}
			for _, node := range sub.Nodes {
				if strings.TrimSpace(node.Name) == best {
					appendNode(node)
				}
			}
			remaining = strings.TrimSpace(strings.TrimPrefix(remaining[len(best):], ","))
		}
	}
	for _, node := range sub.Nodes {
		appendNode(node)
	}
	sub.Nodes = ordered
}

func MigrateSubscriptionNodeOrder(tx *gorm.DB, nodeID int) error {
	var subscriptions []Subcription
	ids := tx.Table("subcription_nodes").Select("subcription_id").Where("node_id = ?", nodeID)
	if err := tx.Select("id", "node_order").Preload("Nodes").Where("id IN (?) AND node_order <> '' AND node_order NOT LIKE ?", ids, nodeOrderIDPrefix+"%").Find(&subscriptions).Error; err != nil {
		return err
	}
	for _, sub := range subscriptions {
		sub.OrderNodes()
		if err := tx.Model(&sub).Update("node_order", encodeNodeOrder(sub.Nodes)).Error; err != nil {
			return err
		}
	}
	return nil
}

// IPlogUpdate 更新订阅日志 (与节点排序无关，保持不变)
func (sub *Subcription) IPlogUpdate() error {
	return DB.Model(sub).Association("SubLogs").Replace(&sub.SubLogs)
}

// Del 删除订阅 (与节点排序无关，保持不变)
func (sub *Subcription) Del() error {
	// 清除多对多关系
	err := DB.Model(sub).Association("Nodes").Clear()
	if err != nil {
		return err
	}
	if err := DB.Model(sub).Association("RelayRoutes").Clear(); err != nil {
		return err
	}
	// 删除主记录，由于 SubLogs 使用 foreignKey，理论上 GORM 应该能级联删除子记录。
	// 但为了确保，你也可以显式删除 SubLogs:
	// DB.Where("subcription_id = ?", sub.ID).Delete(&SubLogs{})
	return DB.Delete(sub).Error
}

// SubscriptionCreation records the immutable request identity before upstream calls.
var ErrSubscriptionCreationUnavailable = errors.New("subscription creation is no longer pending")

type SubscriptionCreation struct {
	Cancelled bool   `gorm:"not null;default:false"`
	Finalized bool   `gorm:"not null;default:false"`
	Key       string `gorm:"column:creation_key;size:32;primaryKey"`
	Digest    string `gorm:"size:64;not null"`
}
