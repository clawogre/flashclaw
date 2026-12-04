package ark

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"git.wolfogre.com/clawogre/flashclaw/internal/model"
)

const (
	managementEndpoint = "https://ark.cn-beijing.volcengineapi.com/"
	region             = "cn-beijing"
	service            = "ark"
	version            = "2024-01-01"
	maxManagementBytes = 2 << 20
)

type Management struct {
	endpoint string
	http     *http.Client
	ak, sk   string
	planKey  string // Used solely to suppress reflected credentials in display fields.
}

func NewManagement(ak, sk, planKey string) *Management {
	return &Management{endpoint: managementEndpoint, ak: ak, sk: sk, planKey: planKey,
		http: &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}}
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func mac(key []byte, message string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(message))
	return h.Sum(nil)
}

func (m *Management) sign(req *http.Request, body string, now time.Time) {
	const signedHeaders = "content-type;host;x-content-sha256;x-date"
	stamp := now.UTC().Format("20060102T150405Z")
	day := stamp[:8]
	hash := digest(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Content-Sha256", hash)
	req.Header.Set("X-Date", stamp)
	headers := "content-type:application/json\nhost:" + req.Host + "\nx-content-sha256:" + hash + "\nx-date:" + stamp + "\n"
	canonical := strings.Join([]string{req.Method, req.URL.EscapedPath(), req.URL.RawQuery, headers, signedHeaders, hash}, "\n")
	scope := strings.Join([]string{day, region, service, "request"}, "/")
	toSign := "HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + digest(canonical)
	key := mac(mac(mac(mac([]byte(m.sk), day), region), service), "request")
	req.Header.Set("Authorization", "HMAC-SHA256 Credential="+m.ak+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+hex.EncodeToString(mac(key, toSign)))
}

func (m *Management) request(ctx context.Context, action, body string, result any) error {
	query := url.Values{"Action": {action}, "Version": {version}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint+"?"+query.Encode(), strings.NewReader(body))
	if err != nil {
		return errors.New("create Ark management request")
	}
	m.sign(req, body, time.Now())
	resp, err := m.http.Do(req)
	if err != nil {
		return fmt.Errorf("request Ark %s failed", action)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("request Ark %s: HTTP %d", action, resp.StatusCode)
	}
	var envelope struct {
		ResponseMetadata struct {
			Error json.RawMessage
		}
		Result json.RawMessage
	}
	data, err := model.ReadProviderErrorBody(resp, maxManagementBytes)
	if err != nil || len(data) > maxManagementBytes || json.Unmarshal(data, &envelope) != nil {
		return fmt.Errorf("invalid Ark %s response", action)
	}
	if raw := envelope.ResponseMetadata.Error; len(raw) != 0 && string(raw) != "null" {
		return fmt.Errorf("request Ark %s: API error", action)
	}
	if len(envelope.Result) == 0 || string(envelope.Result) == "null" || json.Unmarshal(envelope.Result, result) != nil {
		return fmt.Errorf("invalid Ark %s result", action)
	}
	return nil
}

func (m *Management) label(value string) string {
	return model.ProviderLabel(value, m.ak, m.sk, m.planKey)
}

func (m *Management) DiscoverModels(ctx context.Context) ([]model.CatalogEntry, error) {
	var result struct {
		Datas *[]struct{ ModelID string }
	}
	if err := m.request(ctx, "ListArkAgentPlanModel", `{"Edition":"personal"}`, &result); err != nil {
		return nil, err
	}
	if result.Datas == nil {
		return nil, errors.New("invalid Ark model catalog: missing Datas")
	}
	var entries []model.CatalogEntry
	for _, row := range *result.Datas {
		id := row.ModelID
		// Preserve the raw ID in references. Reject unsafe IDs instead of rewriting them.
		if id == "" || len(id) > 256 || m.label(id) == "" ||
			strings.ContainsFunc(id, func(r rune) bool { return !unicode.IsGraphic(r) || unicode.IsSpace(r) }) {
			continue
		}
		entries = append(entries, model.CatalogEntry{ID: id})
	}
	return entries, nil
}

// KnownNonChat recognizes Ark model families with non-chat endpoints.
func KnownNonChat(id string) bool {
	for _, prefix := range []string{"doubao-embedding", "doubao-seed-embedding", "doubao-seedream", "doubao-seedance"} {
		if id == prefix || strings.HasPrefix(id, prefix+"-") {
			return true
		}
	}
	return false
}
