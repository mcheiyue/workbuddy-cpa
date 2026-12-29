// Package wbexecutor 实现 WorkBuddy Chat Completions 执行器的纯逻辑核心。
// 职责：请求 payload 构造、WorkBuddy 出站头、SSE 解析、流式转发、非流聚合、业务错误分类。
// 不依赖 CPA 宿主 ABI；宿主回调通过可注入 seam 传入。
package wbexecutor

import (
	"context"
	"net/http"
)

// ModelResolver 将公开模型 ID 还原为上游内部 key。
// 集成步注入 wbmodels 的实现；未注入时用 identity 回退。
type ModelResolver interface {
	ResolveModel(authID, publicModelID string) (string, error)
}

// identityResolver ponytail: 公开 ID 原样当内部 key，跳过还原。
// 升级路径：注入 wbmodels 实现后删除此回退。
type identityResolver struct{}

func (identityResolver) ResolveModel(_, publicModelID string) (string, error) {
	return publicModelID, nil
}

// Config 执行器依赖注入。
type Config struct {
	// Doer HTTP 传输 seam（宿主 hostRoundTripper 或 httptest）。
	Doer func(*http.Request) (*http.Response, error)
	// StreamDoer 流式上游请求 seam（宿主 host.http.do_stream 桥）。
	// 与 Doer（全缓冲等 EOF，上游 h2 不 END_STREAM 时死锁）不同：立即返回
	// 响应头 + 逐段读取；数据到齐 [DONE] 即收尾，不依赖连接终结。
	StreamDoer StreamDoer
	// StreamEmit 发送裸 JSON chunk 给宿主（禁止带 "data: " 前缀）。
	StreamEmit func(streamID string, payload []byte) error
	// StreamClose 关闭宿主流；message 非空时为错误关闭。
	StreamClose func(streamID string, message string)
	// Resolver 模型 ID 还原；nil 时用 identity 回退。
	Resolver ModelResolver
	Efforts  func(authID, publicModelID string) []string
	// Degrade 账号级连续失败降权门（B2）；nil=不启用。
	Degrade *DegradeGate
	// Egress 出口级瞬时失败退避门（B3）；nil=不启用。
	Egress *EgressGate
	// ContentDegrade 提示词层内容拦截降级门（B4）；nil=不启用。
	ContentDegrade *ContentDegradeGate
	// Refresh 在账号首次收到可确认的 HTTP 401 时刷新凭据；nil=不刷新。
	Refresh func(context.Context, string, Credential) (Credential, error)
	// Auth401Gate 二次 401 后的账号级当日抑制门；nil=不启用。
	Auth401Gate *Auth401Gate
	// OnUsage C4 消耗观测回调：上游 usage.credit 存在（含 0）且 tokens>0 时
	// 触发一次；credit 缺失不触发（ref P0：缺失≠0）。nil=不记。
	OnUsage func(authID, model string, credit float64, tokens int)
}

// StreamDoer 发起流式上游请求；header 为已构造的出站头，body 为最终 payload。
type StreamDoer func(ctx context.Context, method, url string, header http.Header, body []byte) (StreamHandle, error)

// StreamHandle 流式上游响应句柄。
type StreamHandle struct {
	StatusCode int
	Headers    http.Header
	// Read 拉取下一段：payload 为本次到达字节（可空），done=上游流正常结束，
	// err 为传输/上游流错误（非 nil 时调用方应终止）。
	Read func() (payload []byte, done bool, err error)
	// Close 关闭上游流（幂等，失败忽略）。
	Close func()
}

func (c *Config) resolver() ModelResolver {
	if c.Resolver != nil {
		return c.Resolver
	}
	return identityResolver{}
}

func (c Config) efforts(authID, publicModelID string) []string {
	if c.Efforts == nil {
		return nil
	}
	return c.Efforts(authID, publicModelID)
}

// Credential 执行器需要的账号信息子集（从 wbauth.Credential 映射）。
type Credential struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    int64
	UID          string
	DeviceToken  string
	EnterpriseID string
	Domain       string
	Realm        string
}

// ExecuteRequest 发往执行器的请求描述。
type ExecuteRequest struct {
	AuthID         string
	PublicModelID  string
	Payload        []byte // 下游原始 chat completion JSON
	StreamID       string // 流式模式的 stream ID
	ConversationID string // X-Conversation-ID 透传
	ChatBaseURL    string // 上游 base（如 https://copilot.tencent.com）
	Cred           Credential
}
