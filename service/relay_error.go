package service

import (
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

const LogErrorSourceNewAPI = "new_api"

// CaptureUpstreamResponseSource records the peer that answered, not who
// authored an error relayed through that peer.
func CaptureUpstreamResponseSource(c *gin.Context, resp *http.Response, tlsInsecureSkipVerify bool) {
	source := "upstream"
	if strings.TrimSpace(resp.Header.Get("X-CPA-TRACE-ID")) != "" {
		source = "cpa"
	} else if resp.Request != nil && resp.Request.URL != nil {
		target := resp.Request.URL
		if IsConfiguredCPATarget(target) {
			source = "cpa"
		} else if !tlsInsecureSkipVerify && (target.Scheme == "https" || target.Scheme == "wss") && (target.Port() == "" || target.Port() == "443") {
			switch strings.ToLower(target.Hostname()) {
			case "api.openai.com", "chatgpt.com", "api.anthropic.com",
				"generativelanguage.googleapis.com", "aiplatform.googleapis.com",
				"api.x.ai", "api.deepseek.com", "api.elevenlabs.io":
				source = "official"
			}
		}
	}
	common.SetContextKey(c, constant.ContextKeyUpstreamResponseSource, source)
}

// Before CPA selects a credential it can return an error with no trace ID.
// Match the configured service, including its path on shared proxy hosts.
func IsConfiguredCPATarget(target *url.URL) bool {
	common.OptionMapRWMutex.RLock()
	base := common.OptionMap["CliproxyAPIBaseURL"]
	common.OptionMapRWMutex.RUnlock()
	cpa, err := url.Parse(strings.TrimSpace(base))
	if err != nil || cpa.Host == "" || !strings.EqualFold(target.Host, cpa.Host) {
		return false
	}
	scheme := target.Scheme
	switch scheme {
	case "ws":
		scheme = "http"
	case "wss":
		scheme = "https"
	}
	if cpa.Scheme != scheme {
		return false
	}
	prefix := strings.TrimRight(path.Clean("/"+strings.TrimLeft(cpa.Path, "/")), "/")
	targetPath := path.Clean("/" + strings.TrimLeft(target.Path, "/"))
	return targetPath == prefix || strings.HasPrefix(targetPath, prefix+"/")
}

func relayLogErrorSource(c *gin.Context, err *types.NewAPIError) string {
	kind := RelayErrorSource(err)
	if kind == "local" || kind == "channel" {
		return LogErrorSourceNewAPI
	}
	// A WebSocket upgrade can fail with an actual HTTP response.
	if peer := common.GetContextKeyString(c, constant.ContextKeyUpstreamResponseSource); peer != "" {
		return peer
	}
	if kind == "transport" {
		return LogErrorSourceNewAPI
	}
	return "unknown"
}

type RelayRetryOptions struct {
	SameUpstream bool
}

// DecideRelayRetry 统一决定转发重试，并记录可供日志详情展示的原因。
func DecideRelayRetry(c *gin.Context, err *types.NewAPIError, retryTimes int, options ...RelayRetryOptions) PolicyDecision {
	err = types.NormalizeUpstreamCapacityError(err)
	if err == nil {
		return PolicyDecision{Action: "stop", Reason: "request_completed", Source: "system"}
	}
	if c != nil && c.Writer != nil && c.Writer.Written() {
		return PolicyDecision{Action: "stop", Reason: "response_started", Source: "system"}
	}
	// 已锁定的 WebSocket 仅在原连接内重试容量拒绝，不改变渠道、凭据或会话。
	sameUpstreamCapacity := err.GetErrorCode() == types.ErrorCodeUpstreamModelCapacity && len(options) > 0 && options[0].SameUpstream
	if !sameUpstreamCapacity && ShouldSkipRetryAfterChannelAffinityFailure(c) {
		source := RequestPolicy(c).SessionModeSource
		if source == "" {
			source = "session_rule"
		}
		return PolicyDecision{Action: "stop", Reason: "strict_session", Source: source}
	}
	if !sameUpstreamCapacity && GetChannelConstraints(c).SuppressesRetry() {
		return PolicyDecision{Action: "stop", Reason: "pinned_channel", Source: "channel_constraint"}
	}
	if types.IsChannelError(err) {
		return PolicyDecision{Action: "retry", Reason: "channel_error", Source: "system"}
	}
	if types.IsSkipRetryError(err) {
		return PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"}
	}
	if retryTimes <= 0 {
		return PolicyDecision{Action: "stop", Reason: "attempt_budget_exhausted", Source: "global"}
	}
	if err.GetErrorCode() == types.ErrorCodeUpstreamModelCapacity {
		return PolicyDecision{Action: "retry", Reason: "upstream_model_capacity", Source: "system"}
	}
	code := err.StatusCode
	if code >= 200 && code < 300 {
		return PolicyDecision{Action: "stop", Reason: "system_retry_exclusion", Source: "system"}
	}
	if code < 100 || code > 599 {
		return PolicyDecision{Action: "retry", Reason: "unrecognized_status", Source: "system"}
	}
	if operation_setting.IsAlwaysSkipRetryCode(err.GetErrorCode()) || operation_setting.IsAlwaysSkipRetryStatusCode(code) {
		return PolicyDecision{Action: "stop", Reason: "system_retry_exclusion", Source: "system"}
	}
	if operation_setting.ShouldRetryByStatusCode(code) {
		return PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "global"}
	}
	return PolicyDecision{Action: "stop", Reason: "status_not_retryable", Source: "global"}
}

func ShouldRetryRelayError(c *gin.Context, openaiErr *types.NewAPIError, retryTimes int) bool {
	return DecideRelayRetry(c, openaiErr, retryTimes).Action == "retry"
}

func ProcessChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError, relayInfo *relaycommon.RelayInfo) {
	if err == nil {
		return
	}
	upstreamURLs := common.UpstreamAddresses(c)
	logger.LogError(c, common.LogText("channel error (channel #%d, status code: %d): %s", channelError.ChannelId, err.StatusCode, common.LocalLogPreview(err.MaskSensitiveErrorWithStatusCode(upstreamURLs...))))
	if ShouldDisableChannel(err) && channelError.AutoBan {
		reason := err.MaskSensitiveErrorWithStatusCode(upstreamURLs...)
		gopool.Go(func() {
			DisableChannel(channelError, reason)
		})
	}

	RecordRelayErrorLog(c, channelError.ChannelId, err, relayInfo)
}

// RecordRelayErrorLog writes the error log of a failed relay request when
// error logs are on. channelId is 0 for a request that reached no channel.
func RecordRelayErrorLog(c *gin.Context, channelId int, err *types.NewAPIError, relayInfo *relaycommon.RelayInfo) {
	if !constant.ErrorLogEnabled || !types.IsRecordErrorLog(err) {
		return
	}
	userId := c.GetInt("id")
	tokenName := c.GetString("token_name")
	modelName := c.GetString("original_model")
	tokenId := c.GetInt("token_id")
	userGroup := c.GetString("group")
	other := model.NewLogOther()
	if c.Request != nil && c.Request.URL != nil {
		other.SetPublic("request_path", c.Request.URL.Path)
	}
	other.SetPublic("error_type", err.GetErrorType())
	other.SetPublic("error_code", err.GetErrorCode())
	other.SetAdmin("error_source", relayLogErrorSource(c, err))
	other.SetPublic("status_code", err.StatusCode)
	content := err.MaskSensitiveErrorWithStatusCode(common.UpstreamAddresses(c)...)
	if err.GetErrorCode() == types.ErrorCodeUpstreamModelCapacity {
		other.SetAdmin("upstream_error", content)
		other.SetPublic("error_code", "internal_error")
		content = "status_code=500, Internal server error"
	}
	AppendRelayLogAdminInfo(c, relayInfo, other)
	appendRequestPluginRecord(relayInfo, other)
	AppendResponseModelLogInfo(relayInfo, other)
	AppendTaskPluginContextAuditInfo(c, other)
	startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	if startTime.IsZero() {
		startTime = time.Now()
	}
	useTimeSeconds := int(time.Since(startTime).Seconds())
	model.RecordErrorLog(c, userId, channelId, modelName, tokenName, content, tokenId, useTimeSeconds, common.GetContextKeyBool(c, constant.ContextKeyIsStream), userGroup, other)
}
