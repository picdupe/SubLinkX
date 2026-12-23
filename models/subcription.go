package models

import (
	"errors"
	// 用于将配置解析为结构体
	"strings" // 用于处理逗号分隔的字符串

	"gorm.io/gorm"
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
	// 在创建订阅时，如果 sub.Nodes 已经被前端填充并排序，可以将其名称转换为 NodeOrder 字符串
	if len(sub.Nodes) > 0 {
		names := make([]string, len(sub.Nodes))
		for i, node := range sub.Nodes {
			names[i] = node.Name
		}
		sub.NodeOrder = strings.Join(names, ",")
	}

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

// Update 更新订阅
func (sub *Subcription) Update(NewName *Subcription, clients []SubscriptionClientBinding) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var existingSub Subcription
		if err := tx.Where("id = ? or name = ?", sub.ID, sub.Name).First(&existingSub).Error; err != nil {
			return err
		}
		existingSub.Name = NewName.Name
		existingSub.Config = NewName.Config
		if len(NewName.Nodes) > 0 {
			names := make([]string, len(NewName.Nodes))
			for i, node := range NewName.Nodes {
				names[i] = node.Name
			}
			existingSub.NodeOrder = strings.Join(names, ",")
		} else {
			existingSub.NodeOrder = ""
		}
		if err := tx.Save(&existingSub).Error; err != nil {
			return err
		}
		if err := tx.Model(&existingSub).Association("Nodes").Replace(NewName.Nodes); err != nil {
			return err
		}
		if err := tx.Model(&existingSub).Association("RelayRoutes").Replace(NewName.RelayRoutes); err != nil {
			return err
		}
		return SavePendingSubscriptionBindings(tx, existingSub.ID, clients)
	})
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
	// 根据 NodeOrder 字段重新排序 Nodes
	if sub.NodeOrder != "" && len(sub.Nodes) > 0 {
		orderedNames := strings.Split(sub.NodeOrder, ",")
		nodeMap := make(map[string]Node)
		for _, node := range sub.Nodes {
			nodeMap[node.Name] = node
		}

		var reorderedNodes []Node
		for _, name := range orderedNames {
			trimmedName := strings.TrimSpace(name)
			if node, ok := nodeMap[trimmedName]; ok {
				reorderedNodes = append(reorderedNodes, node)
			}
		}
		sub.Nodes = reorderedNodes
	}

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
		// 根据 NodeOrder 字段重新排序每个订阅的 Nodes
		if subs[i].NodeOrder != "" && len(subs[i].Nodes) > 0 {
			orderedNames := strings.Split(subs[i].NodeOrder, ",")
			nodeMap := make(map[string]Node) // 用于快速查找节点对象
			for _, node := range subs[i].Nodes {
				nodeMap[node.Name] = node
			}

			var reorderedNodes []Node
			for _, name := range orderedNames {
				trimmedName := strings.TrimSpace(name)
				if node, ok := nodeMap[trimmedName]; ok {
					reorderedNodes = append(reorderedNodes, node)
				}
			}
			subs[i].Nodes = reorderedNodes
		}
	}
	return subs, nil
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
