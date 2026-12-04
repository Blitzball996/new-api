package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// OpenaiImageHandler handles non-streaming OpenAI image responses
// (generations/edits), returning the parsed usage for billing.
func OpenaiImageHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	responseBody, taskErr := resolveOpenAIImageTask(c, info, responseBody)
	if taskErr != nil {
		return nil, taskErr
	}

	var usageResp dto.SimpleResponse
	err = common.Unmarshal(responseBody, &usageResp)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	if oaiError := usageResp.GetOpenAIError(); oaiError.IsUpstreamError() {
		return nil, types.WithOpenAIError(*oaiError, oaiError.HTTPStatusCode(resp.StatusCode))
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		if len(openAIImageResults(responseBody)) == 0 {
			return nil, newImageTaskError("upstream image response contains no images")
		}
		if resp.StatusCode == http.StatusAccepted {
			resp.StatusCode = http.StatusOK
		}
	}

	// 写入新的 response body
	service.IOCopyBytesGracefully(c, resp, responseBody)

	normalizeOpenAIUsage(&usageResp.Usage)
	applyUsagePostProcessing(info, &usageResp.Usage, responseBody)
	return &usageResp.Usage, nil
}

// normalizeOpenAIUsage maps the OpenAI Images usage shape (input_tokens /
// output_tokens / input_tokens_details) onto the canonical prompt/completion
// fields. It is used only on the OpenAI image relay paths (generations/edits,
// streaming and non-streaming): the image API never returns prompt_tokens /
// completion_tokens, so the overwrite (=) semantics here are equivalent to the
// previous additive (+=) behavior while avoiding any future double-counting if
// both field sets are ever populated. Do not reuse this on chat/embedding paths
// without revisiting the overwrite semantics.
func normalizeOpenAIUsage(usage *dto.Usage) {
	if usage == nil {
		return
	}
	if usage.InputTokens != 0 {
		usage.PromptTokens = usage.InputTokens
	}
	if usage.OutputTokens != 0 {
		usage.CompletionTokens = usage.OutputTokens
	}
	if usage.InputTokensDetails != nil {
		usage.PromptTokensDetails.CachedTokens = usage.InputTokensDetails.CachedTokens
		usage.PromptTokensDetails.CachedCreationTokens = usage.InputTokensDetails.CachedCreationTokens
		usage.PromptTokensDetails.ImageTokens = usage.InputTokensDetails.ImageTokens
		usage.PromptTokensDetails.TextTokens = usage.InputTokensDetails.TextTokens
		usage.PromptTokensDetails.AudioTokens = usage.InputTokensDetails.AudioTokens
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
}

func OpenaiImageStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, "invalid image stream response")
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return OpenaiImageHandler(c, info, resp)
	}
	if !strings.Contains(contentType, "text/event-stream") {
		return OpenaiImageJSONAsStreamHandler(c, info, resp)
	}
	// Reuse the shared streaming engine (helper.StreamScannerHandler) so the
	// image streaming path gets the same ping keepalive, streaming-timeout
	// watchdog, client-disconnect detection, panic recovery and goroutine
	// cleanup as every other relay stream. The scanner delivers only the
	// "data:" payload, so the SSE "event:" line is rebuilt from the JSON "type"
	// field (real OpenAI image events keep event == type).
	usage := &dto.Usage{}
	var lastStreamData []byte

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		raw := common.StringToByteSlice(data)
		lastStreamData = raw
		if isOpenAIImageStreamErrorEvent(raw) {
			// Record the error as a soft error; the scanner drives the final
			// EndReason. HasErrors() flags the failure for logging/handling.
			sr.Error(fmt.Errorf("%s", extractOpenAIImageStreamErrorMessage(raw)))
		}
		var usageResp dto.SimpleResponse
		if err := common.Unmarshal(raw, &usageResp); err == nil {
			normalizeOpenAIUsage(&usageResp.Usage)
			if service.ValidUsage(&usageResp.Usage) {
				usage = &usageResp.Usage
			}
		}
		writeOpenaiImageStreamChunk(c, raw)
	})

	// StreamScannerHandler consumes the upstream [DONE]; re-emit it so the
	// client still receives a terminal data: [DONE].
	if info != nil && info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonDone {
		helper.Done(c)
	}

	applyUsagePostProcessing(info, usage, lastStreamData)
	return usage, nil
}

// writeOpenaiImageStreamChunk rebuilds the SSE frame for an image stream chunk:
// it emits an "event:" line derived from the JSON "type" field (when present)
// followed by the verbatim "data:" payload, mirroring helper.ResponseChunkData.
func writeOpenaiImageStreamChunk(c *gin.Context, data []byte) {
	var payload struct {
		Type string `json:"type"`
	}
	_ = common.Unmarshal(data, &payload)
	if eventName := strings.TrimSpace(payload.Type); eventName != "" {
		c.Render(-1, common.CustomEvent{Data: fmt.Sprintf("event: %s\n", eventName)})
	}
	c.Render(-1, common.CustomEvent{Data: "data: " + string(data)})
	_ = helper.FlushWriter(c)
}

// isOpenAIImageStreamErrorEvent detects upstream error chunks by JSON content
// only ("type" of error/upstream_error, or a non-empty "error" field). The SSE
// "event:" line is not available here: StreamScannerHandler delivers only the
// "data:" payload. A payload carrying just a "message" key is deliberately NOT
// treated as an error to avoid false positives.
func isOpenAIImageStreamErrorEvent(data []byte) bool {
	if !json.Valid(data) {
		return false
	}
	var payload struct {
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
	}
	if err := common.Unmarshal(data, &payload); err != nil {
		return false
	}
	payloadType := strings.ToLower(strings.TrimSpace(payload.Type))
	return payloadType == "error" || payloadType == "upstream_error" || len(payload.Error) > 0
}

func extractOpenAIImageStreamErrorMessage(data []byte) string {
	if len(data) == 0 || !json.Valid(data) {
		return "upstream image stream returned error event"
	}
	var payload struct {
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if err := common.Unmarshal(data, &payload); err != nil {
		return "upstream image stream returned error event"
	}
	if msg := strings.TrimSpace(payload.Message); msg != "" {
		return msg
	}
	if len(payload.Error) > 0 {
		var nested struct {
			Message string `json:"message"`
		}
		if err := common.Unmarshal(payload.Error, &nested); err == nil {
			if msg := strings.TrimSpace(nested.Message); msg != "" {
				return msg
			}
		}
		if msg := strings.TrimSpace(common.JsonRawMessageToString(payload.Error)); msg != "" {
			return msg
		}
	}
	return "upstream image stream returned error event"
}

func OpenaiImageJSONAsStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	responseBody, taskErr := resolveOpenAIImageTask(c, info, responseBody)
	if taskErr != nil {
		return nil, taskErr
	}

	var usageResp dto.SimpleResponse
	if err := common.Unmarshal(responseBody, &usageResp); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	if oaiError := usageResp.GetOpenAIError(); oaiError.IsUpstreamError() {
		return nil, types.WithOpenAIError(*oaiError, oaiError.HTTPStatusCode(resp.StatusCode))
	}

	images := openAIImageResults(responseBody)
	if len(images) == 0 {
		return nil, newImageTaskError("upstream image response contains no images")
	}
	normalizeOpenAIUsage(&usageResp.Usage)
	applyUsagePostProcessing(info, &usageResp.Usage, responseBody)

	helper.SetEventStreamHeaders(c)
	c.Status(http.StatusOK)

	created := gjson.GetBytes(responseBody, "created").Int()
	if created == 0 {
		created = time.Now().Unix()
	}
	if info != nil {
		info.SetFirstResponseTime()
	}
	for _, image := range images {
		payload := map[string]any{
			"type":       "image_generation.completed",
			"created_at": created,
		}
		if image.Url != "" {
			payload["url"] = image.Url
		}
		if image.B64Json != "" {
			payload["b64_json"] = image.B64Json
		}
		if image.RevisedPrompt != "" {
			payload["revised_prompt"] = image.RevisedPrompt
		}
		if service.ValidUsage(&usageResp.Usage) {
			payload["usage"] = usageResp.Usage
		}
		if err := writeOpenaiImageStreamPayload(c, "image_generation.completed", payload); err != nil {
			if info != nil && info.StreamStatus != nil {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
			}
			return &usageResp.Usage, nil
		}
	}
	if err := writeOpenaiImageStreamDone(c); err != nil {
		if info != nil && info.StreamStatus != nil {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
		}
		return &usageResp.Usage, nil
	}
	if info != nil {
		info.ReceivedResponseCount += len(images)
		if info.StreamStatus == nil {
			info.StreamStatus = relaycommon.NewStreamStatus()
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
	}
	return &usageResp.Usage, nil
}

func writeOpenaiImageStreamPayload(c *gin.Context, eventName string, payload any) error {
	data, err := common.Marshal(payload)
	if err != nil {
		return err
	}
	if eventName != "" {
		if _, err := fmt.Fprintf(c.Writer, "event: %s\n", eventName); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", data); err != nil {
		return err
	}
	return helper.FlushWriter(c)
}

func writeOpenaiImageStreamDone(c *gin.Context) error {
	if _, err := fmt.Fprint(c.Writer, "data: [DONE]\n\n"); err != nil {
		return err
	}
	return helper.FlushWriter(c)
}

// imageTaskEnvelope describes the async task shell some compatible
// upstreams (e.g. gpt-image-2) return from /v1/images/generations.
type imageTaskEnvelope struct {
	Object   string `json:"object"`
	Status   string `json:"status"`
	PollPath string `json:"poll_path"`
	PollURL  string `json:"poll_url"`
	Metadata struct {
		Status   string `json:"status"`
		PollPath string `json:"poll_path"`
		PollURL  string `json:"poll_url"`
	} `json:"metadata"`
	// Error may be a plain string or an object {message: ...} depending on
	// the upstream, so keep it raw and parse lazily.
	Error json.RawMessage `json:"error"`
}

// errorMessage extracts a human-readable message from the raw error field,
// accepting both string and {message: string} shapes.
func (e *imageTaskEnvelope) errorMessage() string {
	if len(e.Error) == 0 || string(e.Error) == "null" {
		return ""
	}
	var s string
	if err := common.Unmarshal(e.Error, &s); err == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
	}
	if err := common.Unmarshal(e.Error, &obj); err == nil && obj.Message != "" {
		return obj.Message
	}
	return string(e.Error)
}

func resolveOpenAIImageTask(c *gin.Context, info *relaycommon.RelayInfo, body []byte) ([]byte, *types.NewAPIError) {
	var env imageTaskEnvelope
	if err := common.Unmarshal(body, &env); err != nil || env.Object != "image.generation.task" {
		return body, nil
	}
	resolved, taskErr := env.resolve(body)
	if taskErr != nil {
		return nil, taskErr
	}
	if resolved {
		return body, nil
	}
	var channelBaseURL string
	if info != nil && info.ChannelMeta != nil {
		channelBaseURL = info.ChannelBaseUrl
	}
	targets := env.pollTargets(channelBaseURL)
	if len(targets) == 0 {
		return nil, newImageTaskError("upstream image task is pending but has no polling URL")
	}
	return pollOpenaiImageTask(c, info, targets)
}

func newImageTaskError(message string) *types.NewAPIError {
	return types.NewOpenAIError(errors.New(message), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
}

// resolve treats a queued or processing task as ready only when it includes an image.
func (e *imageTaskEnvelope) resolve(body []byte) (bool, *types.NewAPIError) {
	status := strings.ToLower(strings.TrimSpace(e.Status))
	if status == "" {
		status = strings.ToLower(strings.TrimSpace(e.Metadata.Status))
	}
	switch status {
	case "failed", "failure", "cancelled", "canceled":
		message := e.errorMessage()
		if message == "" {
			message = "upstream image generation task failed"
		}
		return false, newImageTaskError(message)
	}

	if len(openAIImageResults(body)) > 0 {
		return true, nil
	}
	switch status {
	case "succeeded", "success", "completed":
		return false, newImageTaskError("upstream image task completed without images")
	}
	return false, nil
}

// openAIImageResults recognizes the standard data array and the response
// shapes supported by ImageStudio.
func openAIImageResults(body []byte) []dto.ImageData {
	result := gjson.ParseBytes(body)
	for _, path := range []string{"data", "images", "output", "results", "data.data", "data.images"} {
		list := result.Get(path)
		if !list.IsArray() {
			continue
		}
		var images []dto.ImageData
		list.ForEach(func(_, item gjson.Result) bool {
			image := openAIImageResult(item)
			if image.Url != "" || image.B64Json != "" {
				images = append(images, image)
			}
			return true
		})
		if len(images) > 0 {
			return images
		}
	}
	image := openAIImageResult(result)
	if image.Url != "" || image.B64Json != "" {
		return []dto.ImageData{image}
	}
	return nil
}

func openAIImageResult(item gjson.Result) dto.ImageData {
	if item.Type == gjson.String {
		url := strings.TrimSpace(item.Str)
		if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "data:image/") {
			return dto.ImageData{Url: url}
		}
		return dto.ImageData{}
	}
	url := strings.TrimSpace(item.Get("url").Str)
	if url == "" {
		url = strings.TrimSpace(item.Get("image_url").Str)
	}
	base64 := strings.TrimSpace(item.Get("b64_json").Str)
	if base64 == "" {
		base64 = strings.TrimSpace(item.Get("base64").Str)
	}
	return dto.ImageData{Url: url, B64Json: base64, RevisedPrompt: item.Get("revised_prompt").Str}
}

func (env *imageTaskEnvelope) pollTargets(channelBaseURL string) []string {
	var targets []string
	pollPath := env.PollPath
	if pollPath == "" {
		pollPath = env.Metadata.PollPath
	}
	if pollPath != "" && channelBaseURL != "" {
		targets = append(targets, strings.TrimSuffix(channelBaseURL, "/")+pollPath)
	}
	pollURL := env.PollURL
	if pollURL == "" {
		pollURL = env.Metadata.PollURL
	}
	if pollURL != "" {
		targets = append(targets, pollURL)
	}
	return targets
}

// pollOpenaiImageTask polls the upstream task until a terminal state and
// returns the final body, keeping the client-facing call synchronous.
// targets are tried in order: when one keeps returning 404 (route not
// exposed on that host), the next candidate (e.g. upstream poll_url) is
// used. Bounded by RELAY_TIMEOUT (default 5 minutes when unset).
func pollOpenaiImageTask(c *gin.Context, info *relaycommon.RelayInfo, targets []string) ([]byte, *types.NewAPIError) {
	deadline := 5 * time.Minute
	if common.RelayTimeout > 0 {
		deadline = time.Duration(common.RelayTimeout) * time.Second
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), deadline)
	defer cancel()

	if info == nil || info.ChannelMeta == nil {
		return nil, newImageTaskError("missing channel configuration for upstream image task")
	}
	client, err := service.GetHttpClientWithProxy(info.ChannelSetting.Proxy)
	if err != nil {
		return nil, newImageTaskError("could not initialize the proxy for upstream image polling")
	}
	const (
		pollInterval         = 2 * time.Second
		maxConsecutiveErrors = 6
	)
	targetIdx := 0
	consecutiveFailures := 0
	nextPollDelay := time.Duration(0)

	for {
		if err := waitForImageTaskPoll(ctx, nextPollDelay); err != nil {
			return nil, imagePollingContextError(err)
		}

		pollURL := targets[targetIdx]
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
		if err != nil {
			return nil, newImageTaskError("invalid polling URL for upstream image task")
		}
		req.Header.Set("Authorization", "Bearer "+info.ApiKey)

		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, imagePollingContextError(ctx.Err())
			}
			// network error on this target: fail over if another candidate exists
			if targetIdx+1 < len(targets) {
				logger.LogWarn(c, fmt.Sprintf("image task poll target %d failed, trying fallback: %s", targetIdx+1, err.Error()))
				targetIdx++
				consecutiveFailures = 0
				nextPollDelay = 0
				continue
			}
			if consecutiveFailures++; consecutiveFailures < maxConsecutiveErrors {
				logger.LogWarn(c, fmt.Sprintf("image task status request failed, retry %d/%d: %s", consecutiveFailures, maxConsecutiveErrors-1, err.Error()))
				nextPollDelay = imageTaskPollRetryDelay(consecutiveFailures, "")
				continue
			}
			return nil, newImageTaskError("could not reach the upstream image task status endpoint")
		}
		body, err := io.ReadAll(resp.Body)
		service.CloseResponseBodyGracefully(resp)
		if err != nil {
			if ctx.Err() != nil {
				return nil, imagePollingContextError(ctx.Err())
			}
			if consecutiveFailures++; consecutiveFailures < maxConsecutiveErrors {
				logger.LogWarn(c, fmt.Sprintf("image task status response could not be read, retry %d/%d", consecutiveFailures, maxConsecutiveErrors-1))
				nextPollDelay = imageTaskPollRetryDelay(consecutiveFailures, "")
				continue
			}
			return nil, newImageTaskError("could not read the upstream image task status")
		}
		if resp.StatusCode == http.StatusNotFound && targetIdx+1 < len(targets) {
			// poll route not exposed on this host, try the next candidate
			logger.LogWarn(c, fmt.Sprintf("image task poll target %d returned 404, trying fallback", targetIdx+1))
			targetIdx++
			consecutiveFailures = 0
			nextPollDelay = 0
			continue
		}
		if resp.StatusCode != http.StatusOK {
			if isRetryableImageTaskPollStatus(resp.StatusCode) {
				if consecutiveFailures++; consecutiveFailures < maxConsecutiveErrors {
					logger.LogWarn(c, fmt.Sprintf("image task status endpoint returned %d, retry %d/%d", resp.StatusCode, consecutiveFailures, maxConsecutiveErrors-1))
					nextPollDelay = imageTaskPollRetryDelay(consecutiveFailures, resp.Header.Get("Retry-After"))
					continue
				}
			}
			return nil, types.WithOpenAIError(types.OpenAIError{
				Message: fmt.Sprintf("image task poll failed with status %d", resp.StatusCode),
				Type:    "upstream_error",
			}, resp.StatusCode, types.ErrOptionWithSkipRetry())
		}
		var env imageTaskEnvelope
		if err := common.Unmarshal(body, &env); err != nil {
			if consecutiveFailures++; consecutiveFailures < maxConsecutiveErrors {
				logger.LogWarn(c, fmt.Sprintf("image task status response was invalid, retry %d/%d", consecutiveFailures, maxConsecutiveErrors-1))
				nextPollDelay = imageTaskPollRetryDelay(consecutiveFailures, "")
				continue
			}
			return nil, newImageTaskError("invalid upstream image task status response after repeated retries")
		}
		consecutiveFailures = 0
		resolved, taskErr := env.resolve(body)
		if taskErr != nil {
			return nil, taskErr
		}
		if resolved {
			return body, nil
		}
		nextPollDelay = pollInterval
	}
}

func waitForImageTaskPoll(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isRetryableImageTaskPollStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func imageTaskPollRetryDelay(failures int, retryAfter string) time.Duration {
	const (
		minimumRetryDelay = time.Second
		maximumRetryDelay = 10 * time.Minute
		maximumBackoff    = 8 * time.Second
	)

	if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && seconds > 0 {
		if seconds > int(maximumRetryDelay/time.Second) {
			return maximumRetryDelay
		}
		delay := time.Duration(seconds) * time.Second
		return delay
	}
	if retryAt, err := http.ParseTime(retryAfter); err == nil {
		delay := time.Until(retryAt)
		if delay >= minimumRetryDelay {
			if delay > maximumRetryDelay {
				return maximumRetryDelay
			}
			return delay
		}
	}

	delay := minimumRetryDelay
	for attempt := 1; attempt < failures && delay < maximumBackoff; attempt++ {
		delay *= 2
	}
	if delay > maximumBackoff {
		return maximumBackoff
	}
	return delay
}

func imagePollingContextError(err error) *types.NewAPIError {
	status := http.StatusBadGateway
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("upstream image task polling timed out: %w", err)
		status = http.StatusGatewayTimeout
	}
	return types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, status, types.ErrOptionWithSkipRetry())
}
