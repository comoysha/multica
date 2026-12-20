package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
)

const (
	defaultProdAPNsBaseURL    = "https://api.push.apple.com"
	defaultSandboxAPNsBaseURL = "https://api.sandbox.push.apple.com"
	defaultAPNsTokenTTL       = 50 * time.Minute
	defaultAPNsHTTPTimeout    = 10 * time.Second
)

var (
	// ErrInvalidToken indicates APNs permanently rejected the device token
	// (410 Unregistered or 400 BadDeviceToken) so callers should delete it.
	ErrInvalidToken = errors.New("apns: invalid or unregistered device token")
	// ErrRejected indicates a non-token APNs delivery failure.
	ErrRejected = errors.New("apns: push rejected")
)

// Message represents the notification content and custom deep-link payload.
type Message struct {
	Title string
	Body  string
	Badge *int
	Data  map[string]any
}

// Target identifies an APNs device registration.
type Target struct {
	Token       string
	BundleID    string
	Environment string // "production" or "sandbox"
}

// Sender delivers push notifications to mobile devices.
type Sender interface {
	Enabled() bool
	Send(ctx context.Context, target Target, msg Message) error
}

// NoopSender is used when APNs credentials are not configured.
type NoopSender struct{}

func (NoopSender) Enabled() bool                                       { return false }
func (NoopSender) Send(_ context.Context, _ Target, _ Message) error { return nil }

// APNSConfig configures direct HTTP/2 Apple Push Notification service delivery.
type APNSConfig struct {
	KeyID          string
	TeamID         string
	KeyPath        string
	KeyPEM         []byte
	HTTPClient     *http.Client
	ProdBaseURL    string
	SandboxBaseURL string
	TokenTTL       time.Duration
	Now            func() time.Time
}

// APNSClient sends notifications directly to Apple APNs over HTTP/2 using
// ES256-signed provider tokens (.p8 ECDSA P-256 key).
type APNSClient struct {
	keyID          string
	teamID         string
	privateKey     *ecdsa.PrivateKey
	httpClient     *http.Client
	prodBaseURL    string
	sandboxBaseURL string
	tokenTTL       time.Duration
	now            func() time.Time

	mu          sync.Mutex
	cachedJWT   string
	cachedJWTAt time.Time
}

// NewAPNSClientFromEnv constructs an APNSClient from MULTICA_APNS_KEY_ID,
// MULTICA_APNS_TEAM_ID, and MULTICA_APNS_KEY_PATH. When none are set, it
// returns (NoopSender{}, nil) so local development and tests proceed cleanly.
func NewAPNSClientFromEnv() (Sender, error) {
	keyID := strings.TrimSpace(os.Getenv("MULTICA_APNS_KEY_ID"))
	teamID := strings.TrimSpace(os.Getenv("MULTICA_APNS_TEAM_ID"))
	keyPath := strings.TrimSpace(os.Getenv("MULTICA_APNS_KEY_PATH"))

	if keyID == "" && teamID == "" && keyPath == "" {
		return NoopSender{}, nil
	}
	if keyID == "" || teamID == "" || keyPath == "" {
		return NoopSender{}, errors.New("apns partially configured: MULTICA_APNS_KEY_ID, MULTICA_APNS_TEAM_ID, and MULTICA_APNS_KEY_PATH are all required")
	}

	client, err := NewAPNSClient(APNSConfig{
		KeyID:   keyID,
		TeamID:  teamID,
		KeyPath: keyPath,
	})
	if err != nil {
		return NoopSender{}, err
	}
	return client, nil
}

// NewAPNSClient validates config, parses the .p8 private key, and returns a
// ready-to-use APNs HTTP/2 client.
func NewAPNSClient(cfg APNSConfig) (*APNSClient, error) {
	keyID := strings.TrimSpace(cfg.KeyID)
	teamID := strings.TrimSpace(cfg.TeamID)
	if keyID == "" {
		return nil, errors.New("apns: key ID is required")
	}
	if teamID == "" {
		return nil, errors.New("apns: team ID is required")
	}

	pemBytes := cfg.KeyPEM
	if len(pemBytes) == 0 {
		keyPath := strings.TrimSpace(cfg.KeyPath)
		if keyPath == "" {
			return nil, errors.New("apns: key path or key PEM is required")
		}
		var err error
		pemBytes, err = os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("apns: read key file: %w", err)
		}
	}

	privateKey, err := jwt.ParseECPrivateKeyFromPEM(pemBytes)
	if err != nil {
		// Never include key material in error messages.
		return nil, errors.New("apns: invalid .p8 ECDSA private key")
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: defaultAPNsHTTPTimeout,
			Transport: &http.Transport{
				ForceAttemptHTTP2: true,
			},
		}
	}

	prodBaseURL := strings.TrimRight(strings.TrimSpace(cfg.ProdBaseURL), "/")
	if prodBaseURL == "" {
		prodBaseURL = defaultProdAPNsBaseURL
	}
	sandboxBaseURL := strings.TrimRight(strings.TrimSpace(cfg.SandboxBaseURL), "/")
	if sandboxBaseURL == "" {
		sandboxBaseURL = defaultSandboxAPNsBaseURL
	}
	tokenTTL := cfg.TokenTTL
	if tokenTTL <= 0 {
		tokenTTL = defaultAPNsTokenTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &APNSClient{
		keyID:          keyID,
		teamID:         teamID,
		privateKey:     privateKey,
		httpClient:     httpClient,
		prodBaseURL:    prodBaseURL,
		sandboxBaseURL: sandboxBaseURL,
		tokenTTL:       tokenTTL,
		now:            nowFn,
	}, nil
}

// Enabled reports whether APNSClient is configured with a private key.
func (c *APNSClient) Enabled() bool {
	return c != nil && c.privateKey != nil
}

// Send delivers a single alert push notification over HTTP/2 to the target's
// APNs environment (production or sandbox).
func (c *APNSClient) Send(ctx context.Context, target Target, msg Message) error {
	if !c.Enabled() {
		return nil
	}
	token := strings.TrimSpace(target.Token)
	if token == "" {
		return errors.New("apns: device token is required")
	}
	bundleID := strings.TrimSpace(target.BundleID)
	if bundleID == "" {
		return errors.New("apns: bundle_id is required")
	}
	baseURL, err := c.endpointBaseURL(target.Environment)
	if err != nil {
		return err
	}

	jwtToken, err := c.authToken()
	if err != nil {
		return err
	}

	bodyBytes, err := buildAPNSPayload(msg)
	if err != nil {
		return fmt.Errorf("apns: encode payload: %w", err)
	}

	endpoint := baseURL + "/3/device/" + url.PathEscape(token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("apns: build request: %w", err)
	}
	req.Header.Set("authorization", "bearer "+jwtToken)
	req.Header.Set("apns-topic", bundleID)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("content-type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("apns: request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil
	}

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var errResp struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(respBytes, &errResp)

	if isInvalidTokenResponse(resp.StatusCode, errResp.Reason) {
		return fmt.Errorf("%w: status=%d reason=%s", ErrInvalidToken, resp.StatusCode, errResp.Reason)
	}
	return fmt.Errorf("%w: status=%d reason=%s", ErrRejected, resp.StatusCode, errResp.Reason)
}

func isInvalidTokenResponse(statusCode int, reason string) bool {
	if statusCode == http.StatusGone {
		return reason == "" || reason == "Unregistered"
	}
	if statusCode == http.StatusBadRequest {
		return reason == "BadDeviceToken"
	}
	return false
}

func (c *APNSClient) endpointBaseURL(environment string) (string, error) {
	switch environment {
	case "production":
		return c.prodBaseURL, nil
	case "sandbox":
		return c.sandboxBaseURL, nil
	default:
		return "", fmt.Errorf("apns: unsupported environment %q", environment)
	}
}

func (c *APNSClient) authToken() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	if c.cachedJWT != "" && now.Sub(c.cachedJWTAt) < c.tokenTTL {
		return c.cachedJWT, nil
	}

	tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss": c.teamID,
		"iat": now.Unix(),
	})
	tok.Header["kid"] = c.keyID

	signed, err := tok.SignedString(c.privateKey)
	if err != nil {
		return "", errors.New("apns: sign jwt failed")
	}
	c.cachedJWT = signed
	c.cachedJWTAt = now
	return signed, nil
}

func buildAPNSPayload(msg Message) ([]byte, error) {
	aps := map[string]any{
		"sound": "default",
	}
	alert := map[string]any{}
	if title := truncateRunes(normalizePushText(msg.Title), 120); title != "" {
		alert["title"] = title
	}
	if body := truncateRunes(normalizePushText(msg.Body), 240); body != "" {
		alert["body"] = body
	}
	if len(alert) > 0 {
		aps["alert"] = alert
	}
	if msg.Badge != nil {
		aps["badge"] = *msg.Badge
	}

	payload := make(map[string]any, len(msg.Data)+2)
	dataCopy := make(map[string]any, len(msg.Data))
	for k, v := range msg.Data {
		if k == "aps" || k == "body" || k == "" {
			continue
		}
		payload[k] = v
		dataCopy[k] = v
	}
	if len(dataCopy) > 0 {
		// expo-notifications on iOS reads request.content.data from top-level "body".
		payload["body"] = dataCopy
	}
	payload["aps"] = aps

	return json.Marshal(payload)
}

var (
	htmlCommentRE     = regexp.MustCompile(`(?s)<!--.*?-->`)
	markdownLinkRE    = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	markdownHeadingRE = regexp.MustCompile(`(?m)^\s*#{1,6}\s+`)
)

// CleanMarkdownText strips common Markdown/HTML noise so push alerts read
// cleanly on lock screens.
func CleanMarkdownText(s string) string {
	cleaned := htmlCommentRE.ReplaceAllString(s, " ")
	cleaned = markdownLinkRE.ReplaceAllString(cleaned, "$1")
	cleaned = markdownHeadingRE.ReplaceAllString(cleaned, "")
	cleaned = strings.ReplaceAll(cleaned, "**", "")
	return normalizePushText(cleaned)
}

func normalizePushText(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}
