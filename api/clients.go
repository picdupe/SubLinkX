package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"sublink/models"
	"sublink/node"
	"sublink/services"
	"sublink/utils"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const subscriptionTokenLength = 32

func hashSubscriptionToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func GetClient(c *gin.Context) {
	token := strings.ToLower(c.Query("token"))
	if len(token) != subscriptionTokenLength {
		c.String(http.StatusNotFound, "订阅不存在")
		return
	}
	tokenHash := hashSubscriptionToken(token)
	var sub *models.Subcription
	var links, names []string
	var info string
	err := models.DB.Transaction(func(tx *gorm.DB) error {
		var subscriptions []models.Subcription
		if err := tx.Preload("Nodes").Preload("RelayRoutes").Where("access_token_hash = ?", tokenHash).Find(&subscriptions).Error; err != nil {
			return err
		}
		for i := range subscriptions {
			if subtle.ConstantTimeCompare([]byte(subscriptions[i].AccessTokenHash), []byte(tokenHash)) == 1 {
				if sub != nil {
					sub = nil
					return nil
				}
				sub = &subscriptions[i]
			}
		}
		if sub == nil {
			return nil
		}
		sub.OrderNodes()
		sub.OrderRelayRoutes()
		var err error
		links, names, err = subscriptionLinksSnapshot(tx, *sub)
		if err != nil {
			return err
		}
		info = subscriptionQuotaInfoFrom(tx, sub.ID)
		return nil
	})
	if err != nil {
		c.String(http.StatusBadGateway, "读取订阅失败")
		return
	}
	if sub != nil {
		client := c.Query("client")
		if client == "" {
			ua := strings.ToLower(c.GetHeader("User-Agent"))
			switch {
			case strings.Contains(ua, "clash"):
				client = "clash"
			case strings.Contains(ua, "surge"):
				client = "surge"
			default:
				client = "v2ray"
			}
		}
		if info != "" {
			c.Header("Subscription-Userinfo", info)
		}
		switch client {
		case "clash":
			writeClash(c, *sub, links, names)
		case "surge":
			writeSurge(c, *sub, links, names)
		case "v2ray":
			writeV2ray(c, *sub, links, names)
		default:
			c.String(http.StatusBadRequest, "不支持的客户端类型")
		}
		return
	}
	c.String(http.StatusNotFound, "订阅不存在")
}

func fetchSubscription(rawURL string) (string, error) {
	body, err := utils.FetchPublicHTTP(rawURL, 5<<20)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func subscriptionLinksWithNames(sub models.Subcription) ([]string, []string, error) {
	return subscriptionLinksSnapshot(models.DB, sub)
}

func subscriptionLinksSnapshot(db *gorm.DB, sub models.Subcription) ([]string, []string, error) {
	links, names, routeIDs, err := buildSubscriptionLinks(db, sub)
	if err != nil {
		return nil, nil, err
	}
	return filterSubscriptionBindings(db, sub.ID, links, names, routeIDs)
}

func buildSubscriptionLinks(db *gorm.DB, sub models.Subcription) ([]string, []string, []uint, error) {
	originalLinks, originalNames, err := subscriptionNodeLinksWithNames(sub.Nodes)
	if err != nil {
		return nil, nil, nil, err
	}
	routeIDs := make([]uint, len(originalLinks))
	routes := make([]models.RelayRoute, 0, len(sub.RelayRoutes))
	serverIDs := make([]uint, 0, len(sub.RelayRoutes))
	nodeIDs := make([]int, 0, len(sub.RelayRoutes))
	for _, route := range sub.RelayRoutes {
		if route.Enabled && route.PublishEnabled {
			routes = append(routes, route)
			serverIDs = append(serverIDs, route.RelayServerID)
			nodeIDs = append(nodeIDs, route.LandingNodeID)
		}
	}
	if len(routes) == 0 {
		return originalLinks, originalNames, routeIDs, nil
	}
	var servers []models.RelayServer
	if err := db.Where("id IN ? AND enabled = ?", serverIDs, true).Find(&servers).Error; err != nil {
		return nil, nil, nil, err
	}
	serverByID := make(map[uint]models.RelayServer, len(servers))
	for _, server := range servers {
		serverByID[server.ID] = server
	}
	var landingNodes []models.Node
	if err := db.Where("id IN ?", nodeIDs).Find(&landingNodes).Error; err != nil {
		return nil, nil, nil, err
	}
	nodeByID := make(map[int]models.Node, len(landingNodes))
	for _, landing := range landingNodes {
		nodeByID[landing.ID] = landing
	}
	relayLinks := make([]string, 0, len(routes))
	relayNames := make([]string, 0, len(routes))
	for _, route := range routes {
		server, ok := serverByID[route.RelayServerID]
		if !ok {
			continue
		}
		landing, ok := nodeByID[route.LandingNodeID]
		if !ok {
			continue
		}
		displayName := strings.TrimSpace(landing.Name + " | " + route.Name)
		link, err := services.BuildRelaySubscriptionLink(landing.Link, server.PublicHost, route.ListenPort, displayName, route.Protocol)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("派生中转线路 %q 失败: %w", route.Name, err)
		}
		relayLinks = append(relayLinks, link)
		routeIDs = append(routeIDs, route.ID)
		relayNames = append(relayNames, displayName)
	}
	return append(originalLinks, relayLinks...), append(originalNames, relayNames...), routeIDs, nil
}

func subscriptionNodeLinks(nodes []models.Node) ([]string, error) {
	links, _, err := subscriptionNodeLinksWithNames(nodes)
	return links, err
}

func subscriptionNodeLinksWithNames(nodes []models.Node) ([]string, []string, error) {
	var urls []string
	var names []string
	for _, n := range nodes {
		if strings.Contains(n.Link, ",") {
			links := strings.Split(n.Link, ",")
			urls = append(urls, links...)
			for range links {
				names = append(names, n.Name)
			}
			continue
		}
		if strings.HasPrefix(strings.ToLower(n.Link), "http://") || strings.HasPrefix(strings.ToLower(n.Link), "https://") {
			body, err := fetchSubscription(n.Link)
			if err != nil {
				return nil, nil, err
			}
			links := strings.Split(node.Base64Decode(body), "\n")
			urls = append(urls, links...)
			for range links {
				names = append(names, n.Name)
			}
			continue
		}
		urls = append(urls, n.Link)
		names = append(names, n.Name)
	}
	return urls, names, nil
}

func applySubscriptionLinkNames(links, names []string) {
	for i, name := range names {
		if name != "" {
			links[i] = services.WithSubscriptionLinkName(links[i], name)
		}
	}
}

func writeV2ray(c *gin.Context, sub models.Subcription, lines, names []string) {
	applySubscriptionLinkNames(lines, names)
	setSubscriptionHeaders(c, sub.Name, "text/plain; charset=utf-8")
	c.String(http.StatusOK, node.Base64Encode(strings.Join(lines, "\n")+"\n"))
}

func writeClash(c *gin.Context, sub models.Subcription, urls, names []string) {
	var configs node.SqlConfig
	if err := json.Unmarshal([]byte(sub.Config), &configs); err != nil {
		c.String(http.StatusInternalServerError, "配置读取错误")
		return
	}
	output, err := node.EncodeClashWithNames(urls, names, configs)
	if err != nil {
		c.String(http.StatusBadRequest, "%s", err.Error())
		return
	}
	setSubscriptionHeaders(c, sub.Name, "text/plain; charset=utf-8")
	c.String(http.StatusOK, string(output))
}

func writeSurge(c *gin.Context, sub models.Subcription, urls, names []string) {
	applySubscriptionLinkNames(urls, names)
	var configs node.SqlConfig
	if err := json.Unmarshal([]byte(sub.Config), &configs); err != nil {
		c.String(http.StatusInternalServerError, "配置读取错误")
		return
	}
	output, err := node.EncodeSurge(urls, configs)
	if err != nil {
		c.String(http.StatusBadRequest, "%s", err.Error())
		return
	}
	setSubscriptionHeaders(c, sub.Name, "text/plain; charset=utf-8")
	if !strings.Contains(output, "#!MANAGED-CONFIG") {
		output = fmt.Sprintf("#!MANAGED-CONFIG %s interval=86400 strict=false\n%s", c.Request.Host+c.Request.URL.String(), output)
	}
	c.String(http.StatusOK, output)
}

func setSubscriptionHeaders(c *gin.Context, name, contentType string) {
	filename := url.PathEscape(name)
	c.Header("Content-Disposition", "inline; filename*=utf-8''"+filename)
	c.Header("Content-Type", contentType)
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")
	c.Set("subname", name)
}
