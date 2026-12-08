package relay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// 上游返回的内部令牌计数不能作为 Responses 输入回传；保留其余会话元数据。
func sanitizeResponsesInput(input []byte) ([]byte, bool, error) {
	items := gjson.ParseBytes(input)
	if !items.IsArray() {
		return input, false, nil
	}
	var output bytes.Buffer
	var last int
	var changed bool
	var editErr error
	items.ForEach(func(_, item gjson.Result) bool {
		if !item.Get("internal_chat_message_metadata_passthrough.content_token_count").Exists() {
			return true
		}
		var cleaned []byte
		cleaned, editErr = sjson.DeleteBytes([]byte(item.Raw), "internal_chat_message_metadata_passthrough.content_token_count")
		if editErr != nil {
			return false
		}
		output.Write(input[last:item.Index])
		output.Write(cleaned)
		last = item.Index + len(item.Raw)
		changed = true
		return true
	})
	if editErr != nil {
		return nil, false, editErr
	}
	if changed {
		output.Write(input[last:])
		return output.Bytes(), true, nil
	}
	return input, false, nil
}

func sanitizeResponsesPayload(payload []byte) ([]byte, error) {
	input := gjson.GetBytes(payload, "input")
	if !input.IsArray() {
		return payload, nil
	}
	cleaned, changed, err := sanitizeResponsesInput([]byte(input.Raw))
	if err != nil || !changed {
		return payload, err
	}
	return sjson.SetRawBytes(payload, "input", cleaned)
}

// llama.cpp 只接受带明文的 reasoning，并从顶层 tools 读取工具声明。
func normalizeQwen4ResponsesPayload(payload []byte) ([]byte, error) {
	input := gjson.GetBytes(payload, "input")
	if !input.IsArray() {
		return payload, nil
	}
	items := make([]json.RawMessage, 0)
	var tools []json.RawMessage
	changed := false
	for _, item := range input.Array() {
		raw := []byte(item.Raw)
		var err error
		switch item.Get("type").String() {
		case "reasoning":
			if item.Get("content.0.text").Type != gjson.String {
				var summary []string
				for _, part := range item.Get("summary").Array() {
					if part.Get("type").String() == "summary_text" && part.Get("text").String() != "" {
						summary = append(summary, part.Get("text").String())
					}
				}
				changed = true
				if len(summary) == 0 {
					// 不可解读的推理历史没有可转发的内容；相邻消息照常保留。
					continue
				}
				raw, err = sjson.SetBytes(raw, "content", []map[string]string{
					{"type": "reasoning_text", "text": strings.Join(summary, "\n")},
				})
				if err != nil {
					return nil, err
				}
			}
			if !item.Get("summary").IsArray() {
				raw, err = sjson.SetRawBytes(raw, "summary", []byte("[]"))
				changed = true
			}
		case "additional_tools":
			for _, tool := range item.Get("tools").Array() {
				tools = append(tools, json.RawMessage(tool.Raw))
			}
			changed = true
			continue
		case "":
			if item.Get("role").String() == "assistant" && item.Get("content").Exists() {
				raw, err = sjson.SetBytes(raw, "type", "message")
				changed = true
			}
		}
		if err != nil {
			return nil, err
		}
		items = append(items, raw)
	}
	if !changed {
		return payload, nil
	}
	inputJSON, err := common.Marshal(items)
	if err != nil {
		return nil, err
	}
	payload, err = sjson.SetRawBytes(payload, "input", inputJSON)
	if err != nil || len(tools) == 0 {
		return payload, err
	}
	var mergedTools []json.RawMessage
	for _, tool := range gjson.GetBytes(payload, "tools").Array() {
		mergedTools = append(mergedTools, json.RawMessage(tool.Raw))
	}
	toolsJSON, err := common.Marshal(append(mergedTools, tools...))
	if err != nil {
		return nil, err
	}
	return sjson.SetRawBytes(payload, "tools", toolsJSON)
}

// PrepareResponsesRequest applies the same model, conversion and channel rules
// for HTTP and WebSocket requests. The caller closes closer after the attempt;
// passthrough bodies remain owned by the incoming request's BodyStorage.
// The returned adaptor retains route/conversion state for DoRequest/DoResponse.
func PrepareResponsesRequest(c *gin.Context, info *relaycommon.RelayInfo, req *dto.OpenAIResponsesRequest) (relaychannel.Adaptor, common.ReplayableBody, io.Closer, *types.NewAPIError) {
	info.InitChannelMeta(c)
	if info.RelayMode == relayconstant.RelayModeResponsesCompact &&
		!common.SupportsResponsesCompact(info.ChannelType, info.ApiType) {
		return nil, nil, nil, types.NewErrorWithStatusCode(
			fmt.Errorf("unsupported endpoint %q for api type %d", "/v1/responses/compact", info.ApiType),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	request, err := common.DeepCopy(req)
	if err != nil {
		return nil, nil, nil, types.NewError(fmt.Errorf("failed to copy responses request: %w", err), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ModelMappedHelper(c, info, request); err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ApplyReasoningModelSuffix(c, info, request); err != nil {
		return nil, nil, nil, newConvertRequestFailedError(c, info, err)
	}

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return nil, nil, nil, types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)
	qwen4Responses := info.RelayMode == relayconstant.RelayModeResponses &&
		info.OriginModelName == "qwen4" && info.UpstreamModelName == "qwen4-35b-a3b-uncensored"
	if info.ChannelType != constant.ChannelTypeCursor && (model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled) {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return nil, nil, nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
		}
		if apiErr := requestplugin.PassThrough(c, info, storage); apiErr != nil {
			return nil, nil, nil, apiErr
		}
		_, needsSanitize, err := sanitizeResponsesInput(req.Input)
		if err != nil {
			return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		if needsSanitize || (qwen4Responses && gjson.ParseBytes(req.Input).IsArray()) {
			payload, err := storage.Bytes()
			if err != nil {
				return nil, nil, nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
			}
			payload, err = sanitizeResponsesPayload(payload)
			if err != nil {
				return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
			}
			if qwen4Responses {
				payload, err = normalizeQwen4ResponsesPayload(payload)
				if err != nil {
					return nil, nil, nil, newConvertRequestFailedError(c, info, err)
				}
			}
			body, closer, err := relaycommon.NewOutboundJSONBody(payload)
			if err != nil {
				return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
			}
			return adaptor, body, closer, nil
		}
		body := common.NewReplayableBodyReader(storage)
		return adaptor, body, io.NopCloser(body), nil
	}

	convertedRequest, err := adaptor.ConvertOpenAIResponsesRequest(c, info, *request)
	if err != nil {
		return nil, nil, nil, newConvertRequestFailedError(c, info, err)
	}
	relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)
	jsonData, err := common.Marshal(convertedRequest)
	if err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	jsonData, err = relaycommon.RemoveDisabledFields(jsonData, info.ChannelOtherSettings, info.ChannelSetting.PassThroughBodyEnabled)
	if err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	jsonData, apiErr := requestplugin.Outbound(c, info, jsonData)
	if apiErr != nil {
		return nil, nil, nil, apiErr
	}
	if len(info.ParamOverride) > 0 {
		jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
		if err != nil {
			return nil, nil, nil, newAPIErrorFromParamOverride(err)
		}
	}
	if finalizer, ok := adaptor.(relaychannel.ResponsesRequestFinalizer); ok {
		jsonData, err = finalizer.FinalizeResponsesRequest(info, jsonData)
		if err != nil {
			return nil, nil, nil, newConvertRequestFailedError(c, info, err)
		}
	}
	if qwen4Responses {
		jsonData, err = normalizeQwen4ResponsesPayload(jsonData)
		if err != nil {
			return nil, nil, nil, newConvertRequestFailedError(c, info, err)
		}
	}
	// egress reads the body as it is sent, after the channel finalized it.
	if apiErr = requestplugin.Egress(c, info, jsonData); apiErr != nil {
		return nil, nil, nil, apiErr
	}

	jsonData, err = relaycommon.ApplyAdaptiveReasoning(jsonData, info)
	if err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	if _, ok := responsesRequestFromConverted(convertedRequest); ok {
		jsonData, err = sanitizeResponsesPayload(jsonData)
		if err != nil {
			return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
	}

	logger.LogDebug(c, "requestBody: %s", jsonData)
	body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	return adaptor, body, closer, nil
}
