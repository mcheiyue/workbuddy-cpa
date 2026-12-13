// Package wbauth 解析 WorkBuddy 凭据（嵌套/扁平双形态），提供 realm 解析、
// Device OAuth start/poll 和 refresh rotation。
package wbauth

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Provider 是 WorkBuddy 在 CPA 中的 provider 标识。
const Provider = "workbuddy"

// Credential 是归一化后的 WorkBuddy 账号凭据。
type Credential struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    int64 // Unix 秒
	Domain       string
	Realm        string // "cn" 或 "global"
	UID          string
	EnterpriseID string
	Nickname     string
	DeviceToken  string
}

// toStorageJSON 返回嵌套形 JSON（StorageJSON 格式）。
// Email/Label 是宿主凭证管理页的显示元数据（filestore metadata["email"]/["label"]），
// 缺失会让页面 email/account/label 列全空（原生 provider 均有值）。
type storageJSON struct {
	Type  string `json:"type"`
	Email string `json:"email,omitempty"`
	Label string `json:"label,omitempty"`
	Auth  struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresAt    int64  `json:"expiresAt"`
		Domain       string `json:"domain"`
		Realm        string `json:"realm"`
	} `json:"auth"`
	Account struct {
		UID          string `json:"uid"`
		EnterpriseID string `json:"enterpriseId"`
		Nickname     string `json:"nickname"`
	} `json:"account"`
	DeviceToken string `json:"device_token,omitempty"`
}

func (c *Credential) storage() storageJSON {
	var s storageJSON
	s.Type = Provider // 顶层 type：宿主重启扫描按 metadata["type"] 识别 provider，缺它账号被丢（挂起#12）
	s.Email = c.Nickname
	if s.Email == "" {
		s.Email = c.UID // nickname 缺席时也保证凭证管理页 email 列非空
	}
	s.Label = s.Email
	s.Auth.AccessToken = c.AccessToken
	s.Auth.RefreshToken = c.RefreshToken
	s.Auth.ExpiresAt = c.ExpiresAt
	s.Auth.Domain = c.Domain
	s.Auth.Realm = c.Realm
	s.Account.UID = c.UID
	s.Account.EnterpriseID = c.EnterpriseID
	s.Account.Nickname = c.Nickname
	s.DeviceToken = c.DeviceToken
	return s
}

func (c *Credential) marshalStorage() []byte {
	raw, _ := json.Marshal(c.storage())
	return raw
}

// AuthData 转换为 CPA AuthData。fileName 为空时兜底为 ID+".json"，
// 宿主磁盘扫描只认 .json 后缀（clients.go），否则重启后账号被静默跳过。
// refreshLead 是 NextRefreshAfter 相对凭证过期时刻的提前量。
// 宿主 auto_refresh_loop 只在 NextRefreshAfter 到点时才发 refresh，
// 若等于过期时刻则一次失败即 token 已死；ProviderRefreshLead("workbuddy")
// 返回 nil（宿主只注册了 codex/claude/antigravity/kimi/xai/devin/meta），
// 所以提前量只能由插件给出。
const refreshLead = 5 * time.Minute

var unknownExpiryRefreshTime = time.Date(9999, time.December, 31, 23, 59, 59, 0, time.UTC)

// refreshAfterFor 把过期时刻前移 refreshLead，且不早于当前时刻。
// ExpiresAt 缺省（0）时返回远未来，避免宿主立即无限重刷。
// 夹到 now 是为了避免已过期凭证算出「过去很久」的刷新点，那会让宿主立刻重刷并反复失败。
func refreshAfterFor(expiresAt int64) time.Time {
	if expiresAt <= 0 {
		return unknownExpiryRefreshTime
	}
	next := time.Unix(expiresAt, 0).Add(-refreshLead)
	if now := time.Now(); next.Before(now) {
		return now
	}
	return next
}

// authMetadata 是宿主读取 token/过期时间的唯一来源（宿主只把 Metadata 投影进 core Auth）。
// 嵌套自有字段必须同时投影，避免宿主合入旧文件后覆盖新登录；未知过期不写零值。
func (c *Credential) authMetadata() map[string]any {
	s := c.storage()
	md := map[string]any{
		"access_token": c.AccessToken, "auth": s.Auth, "account": s.Account,
		"device_token": s.DeviceToken, "email": s.Email, "label": s.Label,
	}
	if c.RefreshToken != "" {
		md["refresh_token"] = c.RefreshToken
	}
	if c.ExpiresAt > 0 {
		md["expires_at"] = c.ExpiresAt
	}
	return md
}

func (c *Credential) AuthData(fileName string) pluginapi.AuthData {
	label := c.Nickname
	if label == "" {
		label = c.UID
	}
	realm := ResolveRealm(c.Realm, c.Domain)
	id := Provider + "-" + c.UID
	if fileName == "" {
		fileName = id + ".json"
	}
	return pluginapi.AuthData{
		Provider:         Provider,
		ID:               id,
		FileName:         fileName,
		Label:            label,
		StorageJSON:      c.marshalStorage(),
		Metadata:         c.authMetadata(),
		Attributes:       map[string]string{"realm": realm},
		NextRefreshAfter: refreshAfterFor(c.ExpiresAt),
	}
}

// Parse 兼容嵌套形 {"auth":{...},"account":{...}} 和扁平形 {"accessToken":...}。
func Parse(raw []byte) (Credential, error) {
	if len(raw) == 0 {
		return Credential{}, fmt.Errorf("empty auth storage")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return Credential{}, fmt.Errorf("storage_parse_error: %w", err)
	}
	if _, nested := probe["auth"]; nested {
		return parseNested(raw)
	}
	return parseFlat(raw)
}

func parseNested(raw []byte) (Credential, error) {
	var n struct {
		Auth struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
			ExpiresAt    int64  `json:"expiresAt"`
			Domain       string `json:"domain"`
			Realm        string `json:"realm"`
		} `json:"auth"`
		Account struct {
			UID          string `json:"uid"`
			EnterpriseID string `json:"enterpriseId"`
			Nickname     string `json:"nickname"`
		} `json:"account"`
		DeviceToken string `json:"device_token"`
	}
	if err := json.Unmarshal(raw, &n); err != nil {
		return Credential{}, fmt.Errorf("storage_parse_error: %w", err)
	}
	c := Credential{
		AccessToken:  n.Auth.AccessToken,
		RefreshToken: n.Auth.RefreshToken,
		ExpiresAt:    n.Auth.ExpiresAt,
		Domain:       n.Auth.Domain,
		Realm:        n.Auth.Realm,
		UID:          n.Account.UID,
		EnterpriseID: n.Account.EnterpriseID,
		Nickname:     n.Account.Nickname,
		DeviceToken:  n.DeviceToken,
	}
	if strings.TrimSpace(c.AccessToken) == "" {
		return Credential{}, fmt.Errorf("parse_error: missing accessToken")
	}
	return c, nil
}

func parseFlat(raw []byte) (Credential, error) {
	var f struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresAt    int64  `json:"expiresAt"`
		Domain       string `json:"domain"`
		Realm        string `json:"realm"`
		UID          string `json:"uid"`
		EnterpriseID string `json:"enterpriseId"`
		Nickname     string `json:"nickname"`
		DeviceToken  string `json:"device_token"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return Credential{}, fmt.Errorf("storage_parse_error: %w", err)
	}
	c := Credential{
		AccessToken:  f.AccessToken,
		RefreshToken: f.RefreshToken,
		ExpiresAt:    f.ExpiresAt,
		Domain:       f.Domain,
		Realm:        f.Realm,
		UID:          f.UID,
		EnterpriseID: f.EnterpriseID,
		Nickname:     f.Nickname,
		DeviceToken:  f.DeviceToken,
	}
	if strings.TrimSpace(c.AccessToken) == "" {
		return Credential{}, fmt.Errorf("parse_error: missing accessToken")
	}
	return c, nil
}
