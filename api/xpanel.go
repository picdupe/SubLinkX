package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"sublink/models"
	"sublink/utils"

	"gorm.io/gorm"
)

type xPanelCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Seed     string `json:"totp_seed"`
}

type xPanelSession struct {
	mu  panelContextMutex
	jar *cookiejar.Jar
}

// Waiting for another panel request must respect the caller's deadline.
type panelContextMutex struct {
	once sync.Once
	ch   chan struct{}
}

func (m *panelContextMutex) lock(ctx context.Context) (func(), error) {
	m.once.Do(func() { m.ch = make(chan struct{}, 1) })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case m.ch <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-m.ch
			return nil, err
		}
		return func() { <-m.ch }, nil
	}
}

var errXPanelWritePrevented = errors.New("X-Panel client update is no longer allowed")

var xPanelSessions sync.Map
var xPanelMutationLocks [256]panelContextMutex

// Serialize writes to the same panel even when its credentials differ.
func lockXPanelMutation(ctx context.Context, panel string) (func(), error) {
	key := sha256.Sum256([]byte(strings.TrimRight(panel, "/")))
	lock := &xPanelMutationLocks[key[0]]
	return lock.lock(ctx)
}

var doXPanelRequest = utils.DoPublicPanelRequest
var errXPanelClientMissing = errors.New("bound client not found in X-Panel inbound")
var errXPanelSession = errors.New("X-Panel login session expired")
var errXPanelRejected = errors.New("X-Panel rejected the request")
var errXPanelLogin = errors.New("X-Panel automatic login failed")

func xPanelTOTP(seed string, now time.Time) (string, error) {
	seed = strings.ToUpper(strings.Join(strings.Fields(seed), ""))
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimRight(seed, "="))
	if err != nil || len(key) == 0 {
		return "", errors.New("invalid X-Panel TOTP seed")
	}
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(now.Unix()/30))
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := int(sum[len(sum)-1] & 15)
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", value%1000000), nil
}

func (s *xPanelSession) call(ctx context.Context, base, method, path string, payload, result any) error {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid X-Panel URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	for _, cookie := range s.jar.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	resp, err := doXPanelRequest(req)
	if err != nil {
		var dns *net.DNSError
		var cert *tls.CertificateVerificationError
		var network net.Error
		switch {
		case errors.As(err, &dns):
			return errors.New("X-Panel DNS lookup failed")
		case errors.As(err, &cert):
			return errors.New("X-Panel TLS certificate verification failed")
		case errors.As(err, &network) && network.Timeout():
			return errors.New("X-Panel connection or response timed out")
		}
		var op *net.OpError
		if errors.As(err, &op) {
			return fmt.Errorf("X-Panel network %s failed: %v", op.Op, op.Err)
		}
		var endpoint *url.Error
		if errors.As(err, &endpoint) {
			err = endpoint.Err
		}
		return fmt.Errorf("X-Panel request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || (resp.StatusCode >= 300 && resp.StatusCode < 400) {
		return errXPanelSession
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("X-Panel returned HTTP %d", resp.StatusCode)
	}
	s.jar.SetCookies(req.URL, resp.Cookies())
	var envelope struct {
		Success *bool           `json:"success"`
		Object  json.RawMessage `json:"obj"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 5<<20)).Decode(&envelope); err != nil {
		return errors.New("invalid X-Panel response")
	}
	if envelope.Success == nil {
		return errors.New("X-Panel response did not report whether the request succeeded")
	}
	if !*envelope.Success {
		return errXPanelRejected
	}
	if result != nil {
		return json.Unmarshal(envelope.Object, result)
	}
	return nil
}

func xPanelRequest(ctx context.Context, binding models.SubscriptionClientBinding, method, path string, payload, result any) error {
	return xPanelRequestWithSession(ctx, binding, method, path, payload, result, true)
}

func xPanelRequestWithSession(ctx context.Context, binding models.SubscriptionClientBinding, method, path string, payload, result any, reauthenticate bool) error {
	return xPanelRequestChecked(ctx, binding, method, path, payload, result, reauthenticate, nil)
}

func xPanelRequestChecked(ctx context.Context, binding models.SubscriptionClientBinding, method, path string, payload, result any, reauthenticate bool, allowed func() bool) error {
	if method != http.MethodGet && method != http.MethodHead {
		unlock, err := lockXPanelMutation(ctx, binding.PanelURL)
		if err != nil {
			return err
		}
		defer unlock()
	}
	plaintext, err := decryptSubscriptionToken(binding.Token)
	if err != nil {
		return errors.New("cannot decrypt X-Panel credentials")
	}
	key := sha256.Sum256([]byte(strings.TrimRight(binding.PanelURL, "/") + "\x00" + plaintext))
	jar, _ := cookiejar.New(nil)
	value, _ := xPanelSessions.LoadOrStore(key, &xPanelSession{jar: jar})
	session := value.(*xPanelSession)
	unlock, err := session.mu.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	call := func() error {
		if allowed != nil && !allowed() {
			return errXPanelWritePrevented
		}
		return session.call(ctx, binding.PanelURL, method, path, payload, result)
	}
	err = call()
	if !reauthenticate || !errors.Is(err, errXPanelSession) {
		return err
	}
	var credentials xPanelCredentials
	if json.Unmarshal([]byte(plaintext), &credentials) != nil {
		return errors.New("invalid stored X-Panel credentials")
	}
	if err := session.login(ctx, binding.PanelURL, credentials); err != nil {
		return err
	}
	return call()
}

func (session *xPanelSession) login(ctx context.Context, panelURL string, credentials xPanelCredentials) error {
	code, err := xPanelTOTP(credentials.Seed, time.Now())
	if err != nil {
		return err
	}
	if err := session.call(ctx, panelURL, http.MethodPost, "/login", map[string]string{
		"username": credentials.Username, "password": credentials.Password, "twoFactorCode": code,
	}, nil); err != nil {
		if errors.Is(err, errXPanelRejected) {
			return fmt.Errorf("%w: check username, password and current TOTP seed", errXPanelLogin)
		}
		return fmt.Errorf("X-Panel login request: %w", err)
	}
	return nil
}

const xPanelInbounds = "/panel/api/inbounds"

type xPanelInbound struct {
	ID       int    `json:"id"`
	Protocol string `json:"protocol"`
	Settings string `json:"settings"`
}

func (i xPanelInbound) client(id string) (map[string]json.RawMessage, bool) {
	var settings struct {
		Clients []map[string]json.RawMessage `json:"clients"`
	}
	if json.Unmarshal([]byte(i.Settings), &settings) != nil {
		return nil, false
	}
	for _, client := range settings.Clients {
		var uuid string
		_ = json.Unmarshal(client["id"], &uuid)
		if strings.EqualFold(uuid, id) {
			return client, true
		}
	}
	return nil, false
}

func xPanelFindClient(ctx context.Context, binding models.SubscriptionClientBinding) (map[string]json.RawMessage, error) {
	var inbound xPanelInbound
	if err := xPanelRequest(ctx, binding, http.MethodGet, xPanelInbounds+"/get/"+strconv.Itoa(binding.InboundID), nil, &inbound); err != nil {
		return nil, err
	}
	client, ok := inbound.client(binding.UUID)
	if !ok {
		return nil, errXPanelClientMissing
	}
	return client, nil
}

func xPanelGetClient(ctx context.Context, binding models.SubscriptionClientBinding) (map[string]json.RawMessage, error) {
	client, err := xPanelFindClient(ctx, binding)
	if err != nil {
		return nil, err
	}
	var email string
	_ = json.Unmarshal(client["email"], &email)
	if email != binding.Email && (binding.PendingEmail == "" || email != binding.PendingEmail) {
		return nil, errors.New("X-Panel client identity changed")
	}
	return client, nil
}

func xPanelReadTraffic(ctx context.Context, binding models.SubscriptionClientBinding) (panelTraffic, error) {
	client, err := xPanelGetClient(ctx, binding)
	if err != nil {
		return panelTraffic{}, err
	}
	record, err := xPanelTrafficRecordByEmail(ctx, binding, binding.Email)
	if err != nil {
		return panelTraffic{}, err
	}
	traffic := record.panelTraffic
	var enabled bool
	if json.Unmarshal(client["enable"], &enabled) == nil && !enabled {
		traffic.Enabled = &enabled
	}
	if traffic.Up < 0 || traffic.Down < 0 || traffic.Total < 0 || traffic.AllTime < 0 {
		return panelTraffic{}, errors.New("invalid X-Panel traffic values")
	}
	return traffic, nil
}

type xPanelTrafficRecord struct {
	panelTraffic
	ID        int    `json:"id"`
	Email     string `json:"email"`
	InboundID int    `json:"inboundId"`
}

func xPanelTrafficRecordByEmail(ctx context.Context, binding models.SubscriptionClientBinding, email string) (xPanelTrafficRecord, error) {
	var result xPanelTrafficRecord
	var raw json.RawMessage
	if err := xPanelRequest(ctx, binding, http.MethodGet, xPanelInbounds+"/getClientTraffics/"+url.PathEscape(email), nil, &raw); err != nil {
		return result, fmt.Errorf("read X-Panel client traffic: %w", err)
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, fmt.Errorf("decode X-Panel client traffic: %w", err)
	}
	result.AllTimePresent = hasPanelAllTime(raw)
	if result.Email != email || result.InboundID != binding.InboundID {
		return result, errors.New("X-Panel traffic record does not match the bound client")
	}
	if result.Up < 0 || result.Down < 0 || result.Total < 0 || result.AllTime < 0 {
		return result, errors.New("invalid X-Panel traffic values")
	}
	result.UUID = binding.UUID
	return result, nil
}

func xPanelSaveClientChecked(ctx context.Context, binding models.SubscriptionClientBinding, action string, client map[string]json.RawMessage, reauthenticate bool, allowed func() bool) error {
	// Every full-client write can enable an Xray user, including a rename or
	// expiry update. Validate the current persisted deadline at dispatch, under
	// the same panel lock used for the write. Never send a stale enabled payload.
	guard := func() bool {
		var enabled bool
		if json.Unmarshal(client["enable"], &enabled) != nil {
			return false
		}
		if enabled {
			var quota models.SubscriptionQuota
			err := models.DB.First(&quota, "subscription_id = ?", binding.SubscriptionID).Error
			if err != nil && !(errors.Is(err, gorm.ErrRecordNotFound) && binding.SubscriptionID == 0) {
				return false
			}
			if quotaExpired(quota, time.Now()) {
				return false
			}
			if quota.ExpiryDate != "" || quota.PanelExpiryManaged {
				var expiry int64
				if json.Unmarshal(client["expiryTime"], &expiry) != nil || expiry != panelExpiryMillis(quota.ExpiryDate) {
					return false
				}
			}
		}
		return allowed == nil || allowed()
	}
	settings, err := json.Marshal(map[string]any{"clients": []map[string]json.RawMessage{client}})
	if err != nil {
		return err
	}
	return xPanelRequestChecked(ctx, binding, http.MethodPost, xPanelInbounds+action, map[string]any{"id": binding.InboundID, "settings": string(settings)}, nil, reauthenticate, guard)
}

func xPanelClientDisabled(ctx context.Context, binding models.SubscriptionClientBinding) (bool, error) {
	client, err := xPanelGetClient(ctx, binding)
	if err != nil {
		return false, err
	}
	var enabled *bool
	if err := json.Unmarshal(client["enable"], &enabled); err != nil || enabled == nil {
		return false, errors.New("X-Panel did not report the inbound client enable flag")
	}
	return !*enabled, nil
}

func xPanelRestartXray(ctx context.Context, binding models.SubscriptionClientBinding, allowed func() bool) error {
	return xPanelRequestChecked(ctx, binding, http.MethodPost, "/panel/api/server/restartXrayService", nil, nil, false, allowed)
}

func confirmXPanelXrayRunning(ctx context.Context, binding models.SubscriptionClientBinding) error {
	var status struct {
		Xray struct {
			State string `json:"state"`
		} `json:"xray"`
	}
	if err := xPanelRequest(ctx, binding, http.MethodGet, "/panel/api/server/status", nil, &status); err != nil {
		return err
	}
	if status.Xray.State != "running" {
		return errors.New("X-Panel did not confirm Xray is running after restart")
	}
	return nil
}
