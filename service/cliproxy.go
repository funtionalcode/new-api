package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
)

const (
	cliproxyAPIAuthFilesPath  = "/v0/management/auth-files"
	cliproxyAPICallPath       = "/v0/management/api-call"
	cliproxyAPITimeout        = 20 * time.Second
	cliproxyAPIMaxAttempts    = 3
	cliproxyAPIRetryBaseDelay = 300 * time.Millisecond

	CliproxyClaudePlan           = "claude"
	CliproxyClaudePlanPro        = "claude_pro"
	CliproxyClaudePlanMax        = "claude_max"
	CliproxyClaudePlanMax5x      = "claude_max_5x"
	CliproxyClaudePlanMax20x     = "claude_max_20x"
	CliproxyClaudePlanTeam       = "claude_team"
	CliproxyClaudePlanFree       = "claude_free"
	CliproxyClaudePlanEnterprise = "claude_enterprise"
)

type CliproxyAPIClient struct {
	baseURL  string
	password string
	client   *http.Client
}

type CliproxyAuthFile struct {
	AuthIndex string `json:"authIndex"`
	Name      string `json:"name"`
	AuthFile  string `json:"authFile"`
	AccountID string `json:"accountId"`
	PlanType  string `json:"planType"`
	Note      string `json:"note,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Type      string `json:"type,omitempty"`
	Enabled   bool   `json:"enabled"`
}

type cliproxyAuthFilesResponse struct {
	Data  []cliproxyAuthFileResponse `json:"data"`
	Files []cliproxyAuthFileResponse `json:"files"`
}

type cliproxyAuthFileResponse struct {
	AuthIndex      string                `json:"auth_index"`
	CamelAuthIndex string                `json:"authIndex"`
	Name           string                `json:"name"`
	ID             string                `json:"id"`
	AuthFile       string                `json:"authFile"`
	AccountID      string                `json:"account_id"`
	CamelAccountID string                `json:"accountId"`
	PlanType       string                `json:"plan_type"`
	CamelPlanType  string                `json:"planType"`
	AccountType    string                `json:"account_type"`
	Account        string                `json:"account"`
	Email          string                `json:"email"`
	Note           string                `json:"note"`
	Provider       string                `json:"provider"`
	Type           string                `json:"type"`
	Group          string                `json:"group"`
	Balance        cliproxyBalance       `json:"balance"`
	IDToken        cliproxyAuthFileToken `json:"id_token"`
	Disabled       bool                  `json:"disabled"`
	Enabled        *bool                 `json:"enabled"`
}

type cliproxyBalance struct {
	Group string `json:"group"`
}

type cliproxyAuthFileToken struct {
	ChatGPTAccountID string `json:"chatgpt_account_id"`
	PlanType         string `json:"plan_type"`
}

type CliproxyAPICallRequest struct {
	AuthIndex string            `json:"authIndex"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Header    map[string]string `json:"header"`
	Data      string            `json:"data,omitempty"`
}

type CliproxyAPICallResponse struct {
	Status     int            `json:"status"`
	StatusCode int            `json:"status_code"`
	Body       map[string]any `json:"-"`
	Data       map[string]any `json:"-"`
}

func (response *CliproxyAPICallResponse) UnmarshalJSON(data []byte) error {
	var raw struct {
		Status     int `json:"status"`
		StatusCode int `json:"status_code"`
		Body       any `json:"body"`
		Data       any `json:"data"`
	}
	if err := common.Unmarshal(data, &raw); err != nil {
		return err
	}
	response.Status = raw.Status
	response.StatusCode = raw.StatusCode
	response.Body = parseCliproxyAPICallPayload(raw.Body)
	response.Data = parseCliproxyAPICallPayload(raw.Data)
	return nil
}

func parseCliproxyAPICallPayload(value any) map[string]any {
	switch typedValue := value.(type) {
	case map[string]any:
		return typedValue
	case string:
		var data map[string]any
		if err := common.UnmarshalJsonStr(strings.TrimSpace(typedValue), &data); err != nil {
			return nil
		}
		return data
	default:
		return nil
	}
}

func NewCliproxyAPIClient(baseURL string, password string) (*CliproxyAPIClient, error) {
	parsedURL, err := normalizeCliproxyBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	trimmedPassword := strings.TrimSpace(password)
	if trimmedPassword == "" {
		return nil, fmt.Errorf("cliproxyapi 登录密码不能为空")
	}
	return &CliproxyAPIClient{
		baseURL:  parsedURL,
		password: trimmedPassword,
		client:   &http.Client{Timeout: cliproxyAPITimeout},
	}, nil
}

func (client *CliproxyAPIClient) ListAuthFiles(ctx context.Context) ([]CliproxyAuthFile, error) {
	if client == nil {
		return nil, fmt.Errorf("cliproxyapi 客户端不能为空")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, client.baseURL+cliproxyAPIAuthFilesPath, nil)
	if err != nil {
		return nil, fmt.Errorf("创建认证文件请求失败: %w", err)
	}
	client.setAuthHeader(req)

	resp, err := client.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求认证文件列表失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("请求认证文件列表失败，状态码: %d", resp.StatusCode)
	}

	var result cliproxyAuthFilesResponse
	if err := common.DecodeJson(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("解析认证文件列表失败: %w", err)
	}
	return normalizeCliproxyAuthFiles(result), nil
}

func normalizeCliproxyAuthFiles(result cliproxyAuthFilesResponse) []CliproxyAuthFile {
	items := result.Data
	if len(items) == 0 {
		items = result.Files
	}
	files := make([]CliproxyAuthFile, 0, len(items))
	for _, item := range items {
		authFile := firstNonEmpty(item.ID, item.AuthFile)
		nameType := firstNonEmpty(cliproxyAuthFileNameType(item.Name), cliproxyAuthFileNameType(authFile))
		provider := firstNonEmpty(item.Provider, item.Type, nameType)
		fileType := firstNonEmpty(item.Type, item.Provider, nameType)
		files = append(files, CliproxyAuthFile{
			AuthIndex: firstNonEmpty(item.AuthIndex, item.CamelAuthIndex),
			Name:      item.Name,
			AuthFile:  authFile,
			AccountID: firstNonEmpty(item.AccountID, item.CamelAccountID, item.IDToken.ChatGPTAccountID, item.Email, item.Account),
			PlanType:  firstNonEmpty(item.Balance.Group, item.Group, item.IDToken.PlanType, item.PlanType, item.CamelPlanType, cliproxyProviderPlanType(provider, fileType), item.AccountType),
			Note:      item.Note,
			Provider:  provider,
			Type:      fileType,
			Enabled:   item.Enabled == nil && !item.Disabled || item.Enabled != nil && *item.Enabled,
		})
	}
	sort.SliceStable(files, func(i, j int) bool {
		return compareCliproxyAuthFiles(files[i], files[j]) < 0
	})
	return files
}

func cliproxyAuthFileNameType(value string) string {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "\\", "/")
	if normalized == "" {
		return ""
	}
	segments := strings.Split(normalized, "/")
	name := segments[len(segments)-1]
	switch {
	case strings.HasPrefix(name, "claude-"), strings.HasPrefix(name, "claude_"):
		return "claude"
	case strings.HasPrefix(name, "xai-"), strings.HasPrefix(name, "xai_"):
		return "xai"
	case strings.HasPrefix(name, "antigravity-"), strings.HasPrefix(name, "antigravity_"):
		return "antigravity"
	case strings.HasPrefix(name, "meta-"), strings.HasPrefix(name, "meta_"):
		return "meta"
	default:
		return ""
	}
}

func cliproxyProviderPlanType(provider string, fileType string) string {
	if normalizeCliproxyPlan(provider) == "meta" || normalizeCliproxyPlan(fileType) == "meta" {
		return "meta"
	}
	if normalizeCliproxyPlan(provider) == "antigravity" || normalizeCliproxyPlan(fileType) == "antigravity" {
		return "antigravity"
	}
	if normalizeCliproxyPlan(provider) == "claude" || normalizeCliproxyPlan(fileType) == "claude" {
		return CliproxyClaudePlan
	}
	if normalizeCliproxyPlan(provider) == "xai" || normalizeCliproxyPlan(fileType) == "xai" {
		return "xai"
	}
	return ""
}

func normalizeCliproxyPlan(value string) string {
	return strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(value)))
}

func cliproxyPlanRank(value string) int {
	switch normalizeCliproxyPlan(value) {
	case "pro", "pro20x", "planmax", "claudemax", "claudemax20x", "defaultclaudemax20x":
		return 0
	case "prolite", "pro5x", "claudemax5x", "defaultclaudemax5x":
		return 1
	case "team", "planteam", "claudeteam", "claudeenterprise":
		return 2
	case "plus", "planpro", "claudepro":
		return 3
	case "free", "planfree", "claudefree":
		return 4
	default:
		return 5
	}
}

func compareCliproxyAuthFiles(left CliproxyAuthFile, right CliproxyAuthFile) int {
	leftRank := cliproxyPlanRank(left.PlanType)
	rightRank := cliproxyPlanRank(right.PlanType)
	if leftRank != rightRank {
		return leftRank - rightRank
	}
	if leftRank == 5 {
		if planCompare := strings.Compare(strings.ToLower(left.PlanType), strings.ToLower(right.PlanType)); planCompare != 0 {
			return planCompare
		}
	}
	return strings.Compare(strings.ToLower(left.Name), strings.ToLower(right.Name))
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (client *CliproxyAPIClient) CallAPI(ctx context.Context, payload CliproxyAPICallRequest) (*CliproxyAPICallResponse, error) {
	if client == nil {
		return nil, fmt.Errorf("cliproxyapi 客户端不能为空")
	}
	if strings.TrimSpace(payload.AuthIndex) == "" {
		return nil, fmt.Errorf("认证文件索引不能为空")
	}
	if strings.TrimSpace(payload.Method) == "" {
		return nil, fmt.Errorf("请求方法不能为空")
	}
	if strings.TrimSpace(payload.URL) == "" {
		return nil, fmt.Errorf("请求地址不能为空")
	}

	var lastErr error
	for attempt := 1; attempt <= cliproxyAPIMaxAttempts; attempt++ {
		result, err := client.doCallAPI(ctx, payload)
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !isCliproxyTransientCallError(err) || attempt >= cliproxyAPIMaxAttempts {
			break
		}
		delay := cliproxyAPIRetryBaseDelay * time.Duration(attempt)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, lastErr
}

func (client *CliproxyAPIClient) doCallAPI(ctx context.Context, payload CliproxyAPICallRequest) (*CliproxyAPICallResponse, error) {
	body, err := common.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("序列化刷新请求失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, client.baseURL+cliproxyAPICallPath, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("创建刷新请求失败: %w", err)
	}
	client.setAuthHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("刷新额度失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		var body map[string]any
		_ = common.DecodeJson(io.LimitReader(resp.Body, 64*1024), &body)
		if payload.URL == cliproxyMetaQuotaURL {
			return nil, cliproxyMetaQuotaHTTPError(resp.StatusCode, nil, false)
		}
		return nil, &cliproxyHTTPStatusError{
			message:    cliproxyAPIErrorMessage("刷新额度失败，状态码", resp.StatusCode, body),
			statusCode: resp.StatusCode,
		}
	}

	var result CliproxyAPICallResponse
	if err := common.DecodeJson(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("解析刷新结果失败: %w", err)
	}
	normalizeCliproxyAPICallResponse(&result)
	if result.Status >= http.StatusBadRequest {
		body := result.Body
		if len(body) == 0 {
			body = result.Data
		}
		if payload.URL == cliproxyMetaQuotaURL {
			return nil, cliproxyMetaQuotaHTTPError(result.Status, body, true)
		}
		return nil, &cliproxyHTTPStatusError{
			message:    cliproxyAPIErrorMessage("刷新额度失败，上游状态码", result.Status, body),
			statusCode: result.Status,
		}
	}
	return &result, nil
}

func cliproxyAPIErrorMessage(prefix string, status int, body map[string]any) string {
	parts := []string{fmt.Sprintf("%s: %d", prefix, status)}
	var detail struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Details []struct {
			Reason   string `json:"reason"`
			Metadata struct {
				ValidationURL string `json:"validation_url"`
			} `json:"metadata"`
			Links []struct {
				URL string `json:"url"`
			} `json:"links"`
		} `json:"details"`
	}
	if errorBody, ok := body["error"].(map[string]any); ok {
		body = errorBody
	} else if message, ok := body["error"].(string); ok {
		detail.Message = message
	}
	// 保留验证入口，其他 metadata 仍不返回给客户端。
	if raw, err := common.Marshal(body); err == nil {
		_ = common.Unmarshal(raw, &detail)
	}
	candidates := []string{detail.Status}
	var validationURLs []string
	for _, item := range detail.Details {
		candidates = append(candidates, item.Reason)
		validationURLs = append(validationURLs, item.Metadata.ValidationURL)
		for _, link := range item.Links {
			validationURLs = append(validationURLs, link.URL)
		}
	}
	if slices.Contains(candidates, "VALIDATION_REQUIRED") || strings.Contains(strings.ToLower(detail.Message), "verify") {
		validationURLs = append(validationURLs, cliproxyVerificationURLPattern.FindAllString(detail.Message, -1)...)
	}
	candidates = append(candidates, detail.Message)
	for _, item := range candidates {
		item = common.MaskSensitiveInfo(strings.TrimSpace(item))
		if item == "" || slices.Contains(parts, item) {
			continue
		}
		if runes := []rune(item); len(runes) > 512 {
			item = string(runes[:512]) + "…"
		}
		parts = append(parts, item)
	}
	message := strings.Join(parts, "; ")
	var included []string
	for _, rawURL := range validationURLs {
		rawURL = strings.TrimSpace(rawURL)
		parsed, err := url.Parse(rawURL)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || slices.Contains(included, rawURL) {
			continue
		}
		included = append(included, rawURL)
		// 验证链接的查询参数属于可操作入口，不能脱敏或按错误文本长度截断。
		message += "\nvalidation_url: " + rawURL
	}
	return message
}

var cliproxyVerificationURLPattern = regexp.MustCompile(`https://[^\s<>"']+`)

type cliproxyHTTPStatusError struct {
	message    string
	statusCode int
	cause      error
}

func (e *cliproxyHTTPStatusError) Unwrap() error { return e.cause }

func (e *cliproxyHTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	return e.message
}

func isCliproxyTransientCallError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *cliproxyHTTPStatusError
	if errors.As(err, &statusErr) {
		switch statusErr.statusCode {
		case http.StatusTooManyRequests, http.StatusRequestTimeout,
			http.StatusInternalServerError, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	// Network / timeout style failures from http.Client.
	errText := strings.ToLower(err.Error())
	return strings.Contains(errText, "timeout") ||
		strings.Contains(errText, "temporar") ||
		strings.Contains(errText, "connection reset") ||
		strings.Contains(errText, "connection refused") ||
		strings.Contains(errText, "eof") ||
		strings.Contains(errText, "broken pipe")
}

func normalizeCliproxyAPICallResponse(result *CliproxyAPICallResponse) {
	if result.Status == 0 && result.StatusCode > 0 {
		result.Status = result.StatusCode
	}
	if len(result.Body) == 0 && len(result.Data) > 0 {
		result.Body = result.Data
	}
}

func (client *CliproxyAPIClient) setAuthHeader(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+client.password)
	req.Header.Set("Accept", "application/json")
}

func normalizeCliproxyBaseURL(rawURL string) (string, error) {
	trimmedURL := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if trimmedURL == "" {
		return "", fmt.Errorf("cliproxyapi 地址不能为空")
	}
	parsedURL, err := url.Parse(trimmedURL)
	if err != nil {
		return "", fmt.Errorf("cliproxyapi 地址无效: %w", err)
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return "", fmt.Errorf("cliproxyapi 地址仅支持 http 或 https")
	}
	if parsedURL.Host == "" {
		return "", fmt.Errorf("cliproxyapi 地址缺少主机")
	}
	parsedURL.Path = strings.TrimRight(parsedURL.Path, "/")
	parsedURL.RawQuery = ""
	parsedURL.Fragment = ""
	return parsedURL.String(), nil
}
