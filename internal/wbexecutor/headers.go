package wbexecutor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbdevice"
)

const (
	defaultClientVersionCN     = "5.13.2"
	defaultCliVersionCN        = "2.185.0"
	defaultClientVersionGlobal = "5.13.4"
	defaultCliVersionGlobal    = "2.185.0"
	chatCompletionsPath        = "/v2/chat/completions"
	originRefererCN            = "https://www.workbuddy.cn"
	originRefererGlobal        = "https://www.workbuddy.ai"
)

// BuildChatHeaders 在 req 上设置 WorkBuddy chat 出站所需的全部请求头。
// ref: workbuddy2api/internal/upstream/headers.go ChatHeaders + CommonHeaders
func BuildChatHeaders(req *http.Request, cred Credential, conversationID, messageID, traceID string) {
	_ = BuildChatHeadersWithContext(context.Background(), req, cred, conversationID, messageID, traceID)
}

// BuildChatHeadersWithContext is the context-aware variant used by real
// outbound requests so a required host token failure stops before network I/O.
func BuildChatHeadersWithContext(ctx context.Context, req *http.Request, cred Credential, conversationID, messageID, traceID string) error {
	h := req.Header
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json, text/event-stream")
	h.Set("X-Requested-With", "XMLHttpRequest")
	// Origin/Referer 按 realm 切。
	origin := originRefererFor(cred.Realm)
	h.Set("Origin", origin)
	h.Set("Referer", origin+"/")
	// User-Agent: 三段式 WorkBuddy/<ver> <platform>/<ver> CLI/<cliVer>。
	userAgent, clientVersion := workBuddyIdentity(cred.Realm)
	h.Set("User-Agent", userAgent)
	h.Set("X-CodeBuddy-Request", "1")
	h.Set("Accept-Language", acceptLanguage(cred.Realm))
	h.Set("X-Client-Version", clientVersion)
	h.Set("X-Client-Platform", "windows")
	if cred.Realm == "global" {
		h.Set("X-Client-Product", "workbuddy-ai")
	} else {
		h.Set("X-Client-Product", "WorkBuddy")
	}
	h.Set("X-Agent-Core", "agent-cli")
	h.Set("X-Feature-Module", "local-task")
	// Authorization: Bearer token 或 X-No-Authorization。
	if cred.AccessToken != "" {
		h.Set("Authorization", "Bearer "+cred.AccessToken)
	} else {
		h.Set("X-No-Authorization", "1")
	}
	// X-User-Id。
	if cred.UID != "" {
		h.Set("X-User-Id", cred.UID)
	} else {
		h.Set("X-No-User-Id", "1")
	}
	// Enterprise/Domain 头按 realm 分发。
	if cred.Realm == "global" {
		h.Set("X-No-Enterprise-Id", "1")
		h.Set("X-Domain", "www.workbuddy.ai")
	} else {
		if cred.EnterpriseID != "" {
			h.Set("X-Enterprise-Id", cred.EnterpriseID)
		} else {
			h.Set("X-No-Enterprise-Id", "1")
		}
		if cred.Domain != "" {
			h.Set("X-Domain", cred.Domain)
		} else {
			h.Set("X-No-Department-Info", "1")
		}
	}
	// 用量归属头：伪造 WorkBuddy 桌面端指纹。
	h.Set("X-Agent-Purpose", "conversation")
	h.Set("X-IDE-Name", "WorkBuddy")
	h.Set("X-IDE-Type", "WorkBuddy")
	h.Set("X-IDE-Version", clientVersion)
	h.Set("X-Product", "WorkBuddy")
	deviceToken, err := wbdevice.Resolve(ctx, cred.Realm, cred.EnterpriseID, cred.DeviceToken)
	if err != nil {
		return err
	}
	wbdevice.Apply(h, deviceToken)
	// 会话头族。
	if conversationID != "" {
		h.Set("X-Conversation-ID", conversationID)
	}
	if messageID == "" {
		messageID = newMessageID()
	}
	if traceID == "" {
		traceID = messageID
	}
	h.Set("X-Conversation-Request-ID", messageID)
	h.Set("X-Conversation-Message-ID", messageID)
	h.Set("X-Request-ID", messageID)
	h.Set("X-Root-Request-ID", messageID)
	h.Set("X-Trace-ID", traceID)
	// B3 链路头。
	b3Trace := messageID
	if validB3TraceID(b3Trace) {
		h.Set("X-B3-TraceId", b3Trace)
	} else {
		h.Set("X-B3-TraceId", messageID)
	}
	h.Set("X-B3-SpanId", messageID[:16])
	h.Set("X-B3-Sampled", "1")
	// W3C baggage 与同请求的会话、请求和 trace 头保持一致。
	h.Set("baggage", "buddyId=,buddyName="+
		",workbuddy.prompt_request_id="+h.Get("X-Trace-ID")+
		",workbuddy.client_send_time="+strconv.FormatInt(time.Now().UnixMilli(), 10)+
		",codebuddy.session_id="+h.Get("X-Conversation-ID")+
		",workbuddy.client_platform=pc"+
		",codebuddy.conversation_request_id="+h.Get("X-Conversation-Request-ID")+
		",x-agent-intent=craft")
	// X-Machine-ID / X-Session-ID：按 uid 稳定派生。带设备令牌时，
	// worker 已提供官方设备证明，不能再叠加合成设备 ID。
	if cred.UID != "" && (deviceToken.Value == "" || !deviceToken.Dynamic) {
		h.Set("X-Machine-ID", deriveAccountStableID(cred.UID, "machine"))
		h.Set("X-Session-ID", deriveAccountStableID(cred.UID, "session"))
	}
	return nil
}

func originRefererFor(realm string) string {
	if realm == "global" {
		return originRefererGlobal
	}
	return originRefererCN
}

func acceptLanguage(realm string) string {
	if realm == "global" {
		return "en-US"
	}
	return "zh-CN"
}

func workBuddyIdentity(realm string) (string, string) {
	client, cli, platform := defaultClientVersionCN, defaultCliVersionCN, "WorkBuddy"
	if realm == "global" {
		client, cli, platform = defaultClientVersionGlobal, defaultCliVersionGlobal, "WorkBuddy"
	}
	return "WorkBuddy/" + client + " " + platform + "/" + client + " CLI/" + cli, client
}

// deriveAccountStableID 由 uid 稳定派生一个「带连字符的 UUID 形状」标识
// （8-4-4-4-12，版本位固定 4、变体位固定 8），供 X-Machine-ID / X-Session-ID 使用。
//
// 形态必须对齐官方客户端：它的 machineId 取自 OS 硬件 UUID、sessionId 取自
// 「每进程一个 randomUUID」，两者都是带连字符的小写 UUID。早先这里输出 36 位
// 无连字符 hex，与真实客户端形态不符，本身就是一处「网关特征」。
// 取值必须按账号派生而非按进程：官方是「一个进程 = 一台设备」，网关一个进程要
// 同时冒充多台设备，照进程维度取一次会让所有账号共用同一个值，反而把它们关联
// 到同一台机器上，与「每账号一台设备」的隔离口径自相矛盾。
func deriveAccountStableID(uid, purpose string) string {
	sum := sha256.Sum256([]byte("wb2a:" + purpose + ":" + uid))
	h := hex.EncodeToString(sum[:16]) // 32 hex
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

// AccountStableID exposes the chat identity derivation to billing requests.
func AccountStableID(uid, purpose string) string {
	return deriveAccountStableID(uid, purpose)
}

// newMessageID 生成 32 位 hex 消息 ID（对齐 ref: session.NewMessageID 语义）。
func newMessageID() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("msg-%d", time.Now().UnixNano())))
	return hex.EncodeToString(sum[:16])
}

// validB3TraceID 判断 B3 TraceId 是否合法：16 或 32 位 hex。
func validB3TraceID(s string) bool {
	if len(s) != 16 && len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ChatPath 返回 chat completions 的上游路径。
func ChatPath() string { return chatCompletionsPath }
