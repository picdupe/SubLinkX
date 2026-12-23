package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"sublink/node"
)

// BuildRelaySubscriptionLink returns a copy of a node link pointed at a relay
// listener. The original node link is never modified.
func BuildRelaySubscriptionLink(link, relayHost string, relayPort uint16, displayName, protocol string) (string, error) {
	var host string
	var err error
	if protocol == "udp" {
		host, _, err = resolveUDPNodeTarget(link)
	} else if protocol == "tcp" {
		host, _, err = resolveTCPNodeTarget(link)
	} else {
		return "", fmt.Errorf("relay protocol %q is unsupported", protocol)
	}
	if err != nil {
		return "", err
	}
	if err := validateRelayTarget(host); err != nil {
		return "", err
	}
	port := strconv.Itoa(int(relayPort))
	scheme := strings.ToLower(strings.SplitN(link, "://", 2)[0])
	if protocol == "udp" {
		if scheme != "hy" && scheme != "hysteria" && scheme != "hy2" && scheme != "hysteria2" && scheme != "tuic" {
			return "", fmt.Errorf("node protocol %q cannot be derived for UDP relay", scheme)
		}
		u, err := url.Parse(link)
		if err != nil {
			return "", errors.New("invalid UDP node URI")
		}
		u.Host = net.JoinHostPort(relayHost, port)
		u.Fragment = displayName
		return u.String(), nil
	}
	switch scheme {
	case "vless", "trojan", "http", "https":
		u, err := url.Parse(link)
		if err != nil {
			return "", errors.New("invalid node URI")
		}
		u.Host = net.JoinHostPort(relayHost, port)
		u.Fragment = displayName
		return u.String(), nil
	case "vmess":
		return relayVMessLink(link, host, relayHost, port, displayName)
	case "ss":
		return relaySSLink(link, relayHost, port, displayName)
	case "ssr":
		return relaySSRLink(link, relayHost, port, displayName)
	default:
		return "", fmt.Errorf("node protocol %q cannot be derived for a relay subscription", scheme)
	}
}

func WithSubscriptionLinkName(link, name string) string {
	scheme, encoded, ok := strings.Cut(strings.TrimSpace(link), "://")
	if !ok {
		return link
	}
	switch strings.ToLower(scheme) {
	case "vmess":
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(node.Base64Decode(encoded)), &fields); err != nil || fields == nil {
			return link
		}
		fields["ps"], _ = json.Marshal(name)
		if payload, err := json.Marshal(fields); err == nil {
			return scheme + "://" + node.Base64Encode(string(payload))
		}
	case "ssr":
		payload, rawQuery, _ := strings.Cut(node.Base64Decode(encoded), "/?")
		if _, err := node.DecodeSSRURL(link); err != nil {
			return link
		}
		query, err := url.ParseQuery(rawQuery)
		if err == nil {
			query.Set("remarks", node.Base64Encode(name))
			return scheme + "://" + node.Base64Encode(payload+"/?"+query.Encode())
		}
	case "ss", "vless", "trojan", "hy", "hy2", "hysteria", "hysteria2", "tuic":
		base, _, _ := strings.Cut(link, "#")
		fragment := url.URL{Fragment: name}
		return base + "#" + fragment.EscapedFragment()
	}
	return link
}

func relayVMessLink(link, landingHost, relayHost, relayPort, displayName string) (string, error) {
	payload := node.Base64Decode(strings.TrimPrefix(link, "vmess://"))
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &fields); err != nil {
		return "", errors.New("invalid VMess link")
	}
	var tlsMode, serverName string
	_ = json.Unmarshal(fields["tls"], &tlsMode)
	_ = json.Unmarshal(fields["sni"], &serverName)
	if tlsMode != "" && tlsMode != "none" && strings.TrimSpace(serverName) == "" {
		fields["sni"], _ = json.Marshal(landingHost)
	}
	fields["add"], _ = json.Marshal(relayHost)
	fields["port"], _ = json.Marshal(relayPort)
	fields["ps"], _ = json.Marshal(displayName)
	updated, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	return "vmess://" + node.Base64Encode(string(updated)), nil
}

func relaySSLink(link, relayHost, relayPort, displayName string) (string, error) {
	u, err := url.Parse(link)
	if err != nil {
		return "", errors.New("invalid Shadowsocks link")
	}
	userInfo := ""
	query := u.RawQuery
	if u.User != nil && u.Port() != "" {
		userInfo = u.User.String()
	} else {
		decoded := node.Base64Decode(u.Host)
		legacy, parseErr := url.Parse("ss://" + decoded)
		if parseErr != nil || legacy.User == nil || legacy.Port() == "" {
			return "", errors.New("unsupported Shadowsocks link format")
		}
		userInfo = legacy.User.String()
		if query == "" {
			query = legacy.RawQuery
		}
	}
	decodedUserInfo := node.Base64Decode(userInfo)
	if strings.Contains(decodedUserInfo, ":") {
		userInfo = node.Base64Encode(decodedUserInfo)
	}
	var suffix string
	if query != "" {
		suffix = "?" + query
	}
	return "ss://" + userInfo + "@" + net.JoinHostPort(relayHost, relayPort) + suffix + "#" + url.QueryEscape(displayName), nil
}

func relaySSRLink(link, relayHost, relayPort, displayName string) (string, error) {
	decoded := node.Base64Decode(strings.TrimPrefix(link, "ssr://"))
	if _, err := node.DecodeSSRURL(link); err != nil {
		return "", errors.New("invalid ShadowsocksR link")
	}
	addressEnd, err := ssrAddressEnd(decoded)
	if err != nil {
		return "", err
	}
	parts := strings.SplitN(decoded, "/?", 2)
	query := url.Values{}
	if len(parts) == 2 {
		query, err = url.ParseQuery(parts[1])
		if err != nil {
			return "", errors.New("invalid ShadowsocksR query")
		}
	}
	query.Set("remarks", node.Base64Encode(displayName))
	updated := net.JoinHostPort(relayHost, relayPort) + decoded[addressEnd:] + "/?" + query.Encode()
	return "ssr://" + node.Base64Encode(updated), nil
}

func ssrAddressEnd(payload string) (int, error) {
	firstColon := -1
	if strings.HasPrefix(payload, "[") {
		closingBracket := strings.IndexByte(payload, ']')
		if closingBracket < 0 || closingBracket+1 >= len(payload) || payload[closingBracket+1] != ':' {
			return 0, errors.New("invalid ShadowsocksR address")
		}
		firstColon = closingBracket + 1
	} else {
		firstColon = strings.IndexByte(payload, ':')
	}
	if firstColon < 0 {
		return 0, errors.New("invalid ShadowsocksR address")
	}
	secondOffset := strings.IndexByte(payload[firstColon+1:], ':')
	if secondOffset < 0 {
		return 0, errors.New("invalid ShadowsocksR port")
	}
	return firstColon + 1 + secondOffset, nil
}
