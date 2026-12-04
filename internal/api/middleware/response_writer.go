// Package middleware provides Gin HTTP middleware for the CLI Proxy API server.
// It includes a sophisticated response writer wrapper designed to capture and log request and response data,
// including support for streaming responses, without impacting latency.
package middleware

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/httpwire"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	log "github.com/sirupsen/logrus"
)

const requestBodyOverrideContextKey = "REQUEST_BODY_OVERRIDE"
const responseBodyOverrideContextKey = "RESPONSE_BODY_OVERRIDE"
const websocketTimelineOverrideContextKey = "WEBSOCKET_TIMELINE_OVERRIDE"
const requestBodyReadFailedMarker = "[REQUEST BODY READ FAILED]"

// RequestInfo holds essential details of an incoming HTTP request for logging purposes.
type RequestInfo struct {
	URL                 string                      // URL is the request URL.
	Method              string                      // Method is the HTTP method (e.g., GET or POST).
	Headers             map[string][]string         // Headers contains the request headers.
	Body                []byte                      // Body is the raw request body.
	RequestID           string                      // RequestID is the unique identifier for the request.
	Timestamp           time.Time                   // Timestamp is when the request was received.
	deferredBodyCapture *deferredRequestBodyCapture // deferredBodyCapture spools large error-only request bodies.
	bodyReadErr         error                       // A transport error during eager capture.
	bodyReadEagerly     bool
	eagerCaptureErr     error
	eagerCaptureMarker  string
}

func (info *RequestInfo) requestBodyReadError() error {
	if info == nil {
		return nil
	}
	if info.bodyReadErr != nil {
		return info.bodyReadErr
	}
	if info.deferredBodyCapture != nil {
		return info.deferredBodyCapture.readErr
	}
	return nil
}

func (info *RequestInfo) requestBodyIncomplete() bool {
	if info.requestBodyReadError() != nil {
		return true
	}
	if info == nil {
		return false
	}
	if info.bodyReadEagerly {
		return info.eagerCaptureMarker != ""
	}
	capture := info.deferredBodyCapture
	return capture != nil && !capture.skipCapture && capture.bytesRead > 0 && (capture.truncated || !capture.isComplete())
}

// ResponseWriterWrapper wraps the standard gin.ResponseWriter to intercept and log response data.
// It handles both standard and streaming responses and bounds the queue wait for stream logging.
type ResponseWriterWrapper struct {
	gin.ResponseWriter
	body                *bytes.Buffer              // body is a buffer to store the response body for non-streaming responses.
	isStreaming         bool                       // isStreaming indicates whether the response is a streaming type (e.g., text/event-stream).
	streamWriter        logging.StreamingLogWriter // streamWriter is a writer for handling streaming log entries.
	streamBodyStaged    bool
	streamBodyFinal     bool
	chunkChannel        chan []byte                 // chunkChannel is a channel for asynchronously passing response chunks to the logger.
	streamLogDrops      logging.StreamLogDrops      // streamLogDrops counts chunks that could not reach the log writer.
	streamDone          chan struct{}               // streamDone signals when the streaming goroutine completes.
	streamDrain         chan struct{}               // streamDrain cancels sink queue waits when finalization starts draining.
	logger              logging.RequestLogger       // logger is the instance of the request logger service.
	requestInfo         *RequestInfo                // requestInfo holds the details of the original request.
	ginContext          *gin.Context                // ginContext holds the Gin request context for mid-stream error inspection.
	statusCode          int                         // statusCode stores the HTTP status code of the response.
	headers             map[string][]string         // headers stores the response headers.
	logOnErrorOnly      bool                        // logOnErrorOnly enables logging only when an error response is detected.
	deferredAPICapture  *logging.DeferredAPICapture // deferredAPICapture retains bounded upstream request/response attempts for error logs.
	hijacked            bool                        // hijacked reports whether the underlying connection was hijacked.
	panicked            bool                        // panicked records whether a handler panicked (even after committing a 2xx response).
	finalized           bool                        // finalized prevents post-Finalize writes (e.g. outer recovery) from reopening stream writers.
	firstChunkTimestamp time.Time                   // firstChunkTimestamp captures TTFB for streaming responses.
}

// NewResponseWriterWrapper creates and initializes a new ResponseWriterWrapper.
// It takes the original gin.ResponseWriter, a logger instance, and request information.
//
// Parameters:
//   - w: The original gin.ResponseWriter to wrap.
//   - logger: The logging service to use for recording requests.
//   - requestInfo: The pre-captured information about the incoming request.
//
// Returns:
//   - A pointer to a new ResponseWriterWrapper.
func (w *ResponseWriterWrapper) Unwrap() http.ResponseWriter {
	if w == nil {
		return nil
	}
	return w.ResponseWriter
}

func (w *ResponseWriterWrapper) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, errHijack := w.ResponseWriter.Hijack()
	if errHijack == nil {
		w.hijacked = true
	}
	return conn, rw, errHijack
}

func NewResponseWriterWrapper(w gin.ResponseWriter, logger logging.RequestLogger, requestInfo *RequestInfo) *ResponseWriterWrapper {
	return &ResponseWriterWrapper{
		ResponseWriter: w,
		body:           &bytes.Buffer{},
		logger:         logger,
		requestInfo:    requestInfo,
		headers:        make(map[string][]string),
	}
}

// Write wraps the underlying ResponseWriter's Write method to capture response data.
// Streaming chunks are queued for logging after the write to the client.
func (w *ResponseWriterWrapper) Write(data []byte) (int, error) {
	w.closeConnectionIfRequestBodyUnconsumed(w.effectiveStatusCode())
	// Ensure headers are captured before first write
	// This is critical because Write() may trigger WriteHeader() internally
	w.ensureHeadersCaptured()

	n, err := w.ResponseWriter.Write(data)

	if w.isStreaming && w.chunkChannel != nil {
		w.queueStreamingChunk(bytes.Clone(data))
		return n, err
	}

	if w.shouldBufferResponseBody() {
		w.body.Write(data)
	}

	return n, err
}

// FlushError forwards transport errors without bypassing inner middleware.
func (w *ResponseWriterWrapper) FlushError() error {
	return httpwire.FlushResponse(w.ResponseWriter)
}

func (w *ResponseWriterWrapper) effectiveStatusCode() int {
	status := w.statusCode
	if status == 0 {
		if statusWriter, ok := w.ResponseWriter.(interface{ Status() int }); ok && statusWriter != nil {
			status = statusWriter.Status()
		} else {
			status = http.StatusOK
		}
	}
	return status
}

func (w *ResponseWriterWrapper) hasUnconsumedRequestBody() bool {
	if w == nil || w.requestInfo == nil {
		return false
	}
	if len(w.requestInfo.Body) > 0 {
		return false
	}
	if w.requestInfo.deferredBodyCapture != nil {
		return !w.requestInfo.deferredBodyCapture.isComplete()
	}
	return false
}

func (w *ResponseWriterWrapper) closeConnectionIfRequestBodyUnconsumed(statusCode int) {
	if !w.hijacked && statusCode >= http.StatusOK && w.hasUnconsumedRequestBody() {
		w.ResponseWriter.Header().Set("Connection", "close")
		_ = http.NewResponseController(w.ResponseWriter).SetReadDeadline(time.Unix(1, 0))
	}
}

func (w *ResponseWriterWrapper) shouldBufferResponseBody() bool {
	status := w.effectiveStatusCode()
	apiErrors := extractAPIResponseErrors(w.ginContext)
	if status < http.StatusBadRequest {
		if apiErrStatus := actionableAPIResponseErrorStatus(apiErrors); apiErrStatus >= http.StatusBadRequest {
			status = apiErrStatus
		}
	}
	if !w.panicked && isUnroutedNotFound(w.ginContext, status, apiErrors) {
		return false
	}
	if w.logger != nil && w.logger.IsEnabled() {
		return true
	}
	if !w.logOnErrorOnly {
		return false
	}
	return status >= http.StatusBadRequest && status != clienterror.StatusClientClosedRequest
}

// WriteString wraps the underlying ResponseWriter's WriteString method to capture response data.
// Some handlers (and fmt/io helpers) write via io.StringWriter; without this override, those writes
// bypass Write() and would be missing from request logs.
func (w *ResponseWriterWrapper) WriteString(data string) (int, error) {
	w.closeConnectionIfRequestBodyUnconsumed(w.effectiveStatusCode())
	w.ensureHeadersCaptured()

	n, err := w.ResponseWriter.WriteString(data)

	if w.isStreaming && w.chunkChannel != nil {
		w.queueStreamingChunk([]byte(data))
		return n, err
	}

	if w.shouldBufferResponseBody() {
		w.body.WriteString(data)
	}
	return n, err
}

func (w *ResponseWriterWrapper) queueStreamingChunk(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	if w.firstChunkTimestamp.IsZero() {
		w.firstChunkTimestamp = time.Now()
	}
	w.streamLogDrops.Enqueue(w.chunkChannel, chunk)
}

// WriteHeader wraps the underlying ResponseWriter's WriteHeader method.
// It captures the status code, detects if the response is streaming based on the Content-Type header,
// and initializes the appropriate logging mechanism (standard or streaming).
func (w *ResponseWriterWrapper) WriteHeader(statusCode int) {
	if w.ResponseWriter.Written() {
		if statusCode >= http.StatusBadRequest && statusCode != clienterror.StatusClientClosedRequest {
			w.panicked = true
		}
		return
	}
	w.statusCode = statusCode
	w.closeConnectionIfRequestBodyUnconsumed(statusCode)

	// Capture response headers using the new method
	w.captureCurrentHeaders()

	// Detect streaming based on Content-Type
	contentType := w.ResponseWriter.Header().Get("Content-Type")
	w.isStreaming = w.detectStreaming(contentType) || w.streamWriter != nil

	// If streaming, initialize streaming log writer once and refresh uncommitted status updates.
	if !w.finalized && w.isStreaming && w.logger != nil && w.logger.IsEnabled() {
		if w.streamWriter == nil {
			if !w.panicked && isUnroutedNotFound(w.ginContext, statusCode, extractAPIResponseErrors(w.ginContext)) {
				w.isStreaming = false
			} else {
				requestBody := w.currentCapturedRequestBody()
				bodyFinal := w.requestInfo.bodyReadEagerly || len(w.requestInfo.Body) > 0
				if w.requestInfo.bodyReadEagerly || w.requestInfo.requestBodyReadError() != nil {
					var errCapture error
					requestBody, errCapture = w.extractRequestBody(nil)
					bodyFinal = bodyFinal || errCapture == nil
				}
				streamWriter, err := w.logger.LogStreamingRequest(
					w.requestInfo.URL,
					w.requestInfo.Method,
					w.requestInfo.Headers,
					requestBody,
					w.requestInfo.RequestID,
				)
				if err == nil && streamWriter != nil {
					chunkChan := make(chan []byte, logging.StreamLogQueueDepth)
					doneChan := make(chan struct{})
					drainChan := make(chan struct{})
					w.streamWriter = streamWriter
					w.streamBodyStaged = len(requestBody) > 0
					w.streamBodyFinal = bodyFinal
					w.chunkChannel = chunkChan
					w.streamDone = doneChan
					w.streamDrain = drainChan

					// Start async chunk processor with captured locals so Finalize clearing fields cannot race.
					go processStreamingChunks(doneChan, chunkChan, streamWriter, drainChan)

					// Write status immediately
					_ = streamWriter.WriteStatus(statusCode, w.headers)
				}
			}
		} else {
			_ = w.streamWriter.WriteStatus(statusCode, w.headers)
		}
	}

	// Call original WriteHeader
	w.ResponseWriter.WriteHeader(statusCode)
}

// ensureHeadersCaptured is a helper function to make sure response headers are captured.
// It is safe to call this method multiple times; it will always refresh the headers
// with the latest state from the underlying ResponseWriter.
func (w *ResponseWriterWrapper) ensureHeadersCaptured() {
	// Always capture the current headers to ensure we have the latest state
	w.captureCurrentHeaders()
}

// captureCurrentHeaders reads all headers from the underlying ResponseWriter and stores them
// in the wrapper's headers map. It creates copies of the header values to prevent race conditions.
func (w *ResponseWriterWrapper) captureCurrentHeaders() {
	// Initialize headers map if needed
	if w.headers == nil {
		w.headers = make(map[string][]string)
	}

	// Capture all current headers from the underlying ResponseWriter
	for key, values := range w.ResponseWriter.Header() {
		// Make a copy of the values slice to avoid reference issues
		headerValues := make([]string, len(values))
		copy(headerValues, values)
		w.headers[key] = headerValues
	}
}

// detectStreaming determines if a response should be treated as a streaming response.
// It checks for a "text/event-stream" Content-Type or a '"stream": true'
// field in the original request body.
func (w *ResponseWriterWrapper) detectStreaming(contentType string) bool {
	// Check Content-Type for Server-Sent Events
	if strings.Contains(contentType, "text/event-stream") {
		return true
	}

	// If a concrete Content-Type is already set (e.g., application/json for error responses),
	// treat it as non-streaming instead of inferring from the request payload.
	if strings.TrimSpace(contentType) != "" {
		return false
	}

	// Only fall back to request payload hints when Content-Type is not set yet.
	if body := w.currentCapturedRequestBody(); len(body) > 0 {
		return bytes.Contains(body, []byte(`"stream": true`)) ||
			bytes.Contains(body, []byte(`"stream":true`))
	}

	return false
}

func (w *ResponseWriterWrapper) currentCapturedRequestBody() []byte {
	if w == nil || w.requestInfo == nil {
		return nil
	}
	if len(w.requestInfo.Body) > 0 {
		return w.requestInfo.Body
	}
	if w.requestInfo.deferredBodyCapture == nil || w.requestInfo.deferredBodyCapture.bytesRead == 0 {
		return nil
	}
	// Header classification can run while the handler is still reading. Only
	// freeze the deferred capture here when the request body has been consumed.
	if !w.requestInfo.deferredBodyCapture.isComplete() {
		return nil
	}
	body, marker, errRead := w.requestInfo.deferredBodyCapture.Bytes()
	if errRead != nil || len(body) == 0 {
		return nil
	}
	body = decodeCapturedRequestBodyForLogWithLimit(body, w.requestContentEncoding(), maxDeferredErrorRequestBodyBytes)
	if marker == "" {
		w.requestInfo.Body = body
	}
	return body
}

// processStreamingChunks runs in a separate goroutine to process response chunks from the chunkChannel.
// It asynchronously writes each chunk to the streaming log writer.
func processStreamingChunks(done chan struct{}, chunkChan <-chan []byte, streamWriter logging.StreamingLogWriter, drain <-chan struct{}) {
	defer close(done)

	writeChunk := streamWriter.WriteChunkAsync
	if writer, ok := streamWriter.(interface{ WriteChunkAsyncUntil([]byte, <-chan struct{}) }); ok {
		writeChunk = func(chunk []byte) { writer.WriteChunkAsyncUntil(chunk, drain) }
	}

	for chunk := range chunkChan {
		writeChunk(chunk)
	}
}

func (w *ResponseWriterWrapper) drainStreamingChunks() {
	// Keep queue draining from adding a sink wait for every retained chunk. Built-in sinks
	// count rejected tail chunks and publish their drop marker instead.
	if w.streamDrain != nil {
		close(w.streamDrain)
		w.streamDrain = nil
	}
	if w.chunkChannel != nil {
		close(w.chunkChannel)
		w.chunkChannel = nil
	}
	if w.streamDone != nil {
		<-w.streamDone
		w.streamDone = nil
	}
}

// Finalize completes the logging process for the request and response.
// For streaming responses, it closes the chunk channel and the stream writer.
// For non-streaming responses, it logs the complete request and response details,
// including any API-specific request/response data stored in the Gin context.
func (w *ResponseWriterWrapper) Finalize(c *gin.Context) (finalizeErr error) {
	if w == nil || w.finalized {
		return nil
	}
	w.finalized = true
	if w.requestInfo != nil && w.requestInfo.deferredBodyCapture != nil {
		defer func() {
			if finalizeErr == nil {
				w.requestInfo.deferredBodyCapture.Cleanup()
			}
		}()
	}
	defer w.closeDeferredAPICapture(c)
	if w.logger == nil {
		return nil
	}

	finalStatusCode := w.statusCode
	if finalStatusCode == 0 {
		if statusWriter, ok := w.ResponseWriter.(interface{ Status() int }); ok {
			finalStatusCode = statusWriter.Status()
		} else {
			finalStatusCode = 200
		}
	}

	var slicesAPIResponseError []*interfaces.ErrorMessage
	apiResponseError, isExist := c.Get("API_RESPONSE_ERROR")
	if isExist {
		if apiErrors, ok := apiResponseError.([]*interfaces.ErrorMessage); ok {
			slicesAPIResponseError = apiErrors
		}
	}
	if finalStatusCode < http.StatusBadRequest {
		if errStatus := actionableAPIResponseErrorStatus(slicesAPIResponseError); errStatus >= http.StatusBadRequest {
			finalStatusCode = errStatus
		}
	}

	hasAPIError := w.panicked || hasActionableError(c, finalStatusCode, slicesAPIResponseError)
	forceLog := w.logOnErrorOnly && hasAPIError && !w.logger.IsEnabled()
	websocketTimelineSource := w.extractWebsocketTimelineSource(c)
	apiRequestSource := w.extractAPIRequestSource(c)
	apiResponseSource := w.extractAPIResponseSource(c)
	apiWebsocketTimelineSource := w.extractAPIWebsocketTimelineSource(c)
	defer func() {
		if finalizeErr == nil {
			cleanupFileBodySources(websocketTimelineSource, apiRequestSource, apiResponseSource, apiWebsocketTimelineSource)
		}
	}()
	if (!w.logger.IsEnabled() && !forceLog) || (!w.panicked && isUnroutedNotFound(c, finalStatusCode, slicesAPIResponseError)) {
		return w.discardStreamingLogWriter()
	}

	if w.isStreaming && w.streamWriter != nil {
		w.drainStreamingChunks()
		errCapture := w.finishStreamingRequestBody(c)

		w.reportStreamLogDrops(w.streamWriter)
		w.streamWriter.SetFirstChunkTimestamp(w.firstChunkTimestamp)

		// Write API Request and Response to the streaming log before closing
		apiRequest := w.extractAPIRequest(c)
		apiResponse := w.extractAPIResponse(c)
		if sourceWriter, ok := w.streamWriter.(interface {
			WriteAPIRequestSource(*logging.FileBodySource) error
			WriteAPIResponseSource(*logging.FileBodySource) error
		}); ok {
			if len(apiRequest) > 0 {
				_ = w.streamWriter.WriteAPIRequest(apiRequest)
			}
			if apiRequestSource != nil && apiRequestSource.HasPayload() {
				_ = sourceWriter.WriteAPIRequestSource(apiRequestSource)
			}
			if len(apiResponse) > 0 {
				_ = w.streamWriter.WriteAPIResponse(apiResponse)
			}
			if apiResponseSource != nil && apiResponseSource.HasPayload() {
				_ = sourceWriter.WriteAPIResponseSource(apiResponseSource)
			}
		} else {
			var errMerge error
			apiRequest, errMerge = mergeFileBodySource(apiRequest, apiRequestSource)
			if errMerge != nil {
				return w.finishIncompleteStreamLog(errors.Join(errCapture, errMerge))
			}
			apiResponse, errMerge = mergeFileBodySource(apiResponse, apiResponseSource)
			if errMerge != nil {
				return w.finishIncompleteStreamLog(errors.Join(errCapture, errMerge))
			}
			if len(apiRequest) > 0 {
				_ = w.streamWriter.WriteAPIRequest(apiRequest)
			}
			if len(apiResponse) > 0 {
				_ = w.streamWriter.WriteAPIResponse(apiResponse)
			}
		}
		apiWebsocketTimeline := w.extractAPIWebsocketTimeline(c)
		var errMerge error
		apiWebsocketTimeline, errMerge = mergeFileBodySource(apiWebsocketTimeline, apiWebsocketTimelineSource)
		if errMerge != nil {
			return w.finishIncompleteStreamLog(errors.Join(errCapture, errMerge))
		}
		if len(apiWebsocketTimeline) > 0 {
			_ = w.streamWriter.WriteAPIWebsocketTimeline(apiWebsocketTimeline)
		}
		if finalStatusCode >= http.StatusBadRequest {
			_ = w.streamWriter.WriteStatus(finalStatusCode, nil)
		}
		if len(slicesAPIResponseError) > 0 {
			_ = w.streamWriter.WriteAPIResponseErrors(slicesAPIResponseError)
		}
		errClose := w.streamWriter.Close()
		w.streamWriter = nil
		return errors.Join(errCapture, errClose)
	}

	apiRequest := w.extractAPIRequest(c)
	if forceLog && len(apiRequest) == 0 {
		apiRequest = w.extractDeferredAPIRequest(c)
	}
	apiResponse := w.extractAPIResponse(c)
	if forceLog {
		if deferredResponse := w.extractDeferredAPIResponse(c); len(deferredResponse) > 0 {
			apiResponse = deferredResponse
		}
	}
	requestBody, errCapture := w.extractRequestBody(c)
	websocketInterrupted := c.GetBool(logging.RequestLogInterruptedContextKey)
	websocketTimeline := w.extractWebsocketTimeline(c)
	if websocketInterrupted {
		websocketTimeline = append(websocketTimeline, "\n[RESPONSE WEBSOCKET INTERRUPTED]\n"...)
	}
	incomplete := errCapture != nil || w.requestInfo.requestBodyIncomplete() || websocketInterrupted
	errLog := w.logRequest(requestBody, finalStatusCode, w.cloneHeaders(), w.extractResponseBody(c), websocketTimeline, websocketTimelineSource, apiRequest, apiRequestSource, apiResponse, apiResponseSource, w.extractAPIWebsocketTimeline(c), apiWebsocketTimelineSource, w.extractAPIResponseTimestamp(c), slicesAPIResponseError, forceLog, incomplete)
	return errors.Join(errCapture, errLog)
}

func (w *ResponseWriterWrapper) finishStreamingRequestBody(c *gin.Context) error {
	info := w.requestInfo
	if info == nil {
		return nil
	}
	capture := info.deferredBodyCapture
	needsUpdate := info.bodyReadEagerly || (capture != nil && !capture.skipCapture && (capture.bytesRead > 0 || capture.readErr != nil))
	if w.streamBodyFinal || !needsUpdate {
		if info.requestBodyIncomplete() {
			w.markStreamRequestBodyIncomplete()
		}
		return info.eagerCaptureErr
	}

	body, marker, errCapture := w.requestBodyForLog(c)
	if info.requestBodyIncomplete() || errCapture != nil {
		w.markStreamRequestBodyIncomplete()
	}
	if errCapture != nil && w.streamBodyStaged && !info.bodyReadEagerly {
		// The earlier snapshot came from the complete read. A failed reread
		// cannot replace it with a shorter body or just a marker.
		if writer, ok := w.streamWriter.(interface{ AppendCapturedRequestBodyMarker(string) error }); ok {
			return errors.Join(errCapture, writer.AppendCapturedRequestBodyMarker(marker))
		}
		return errCapture
	}
	if len(body) == 0 && marker == "" {
		return errCapture
	}
	writer, ok := w.streamWriter.(interface{ SetCapturedRequestBody([]byte) })
	if !ok {
		return errors.Join(errCapture, errors.New("streaming log writer cannot accept the final request body"))
	}
	writer.SetCapturedRequestBody(appendRequestBodyMarker(body, marker))
	return errCapture
}

func (w *ResponseWriterWrapper) markStreamRequestBodyIncomplete() {
	if writer, ok := w.streamWriter.(interface{ MarkRequestBodyIncomplete() }); ok {
		writer.MarkRequestBodyIncomplete()
		return
	}
	w.markStreamLogIncomplete()
}

func (w *ResponseWriterWrapper) finishIncompleteStreamLog(err error) error {
	w.markStreamLogIncomplete()
	errClose := w.streamWriter.Close()
	w.streamWriter = nil
	return errors.Join(err, errClose)
}

func (w *ResponseWriterWrapper) markStreamLogIncomplete() {
	if writer, ok := w.streamWriter.(interface{ MarkIncomplete() }); ok {
		writer.MarkIncomplete()
	}
}

func (w *ResponseWriterWrapper) cloneHeaders() map[string][]string {
	w.ensureHeadersCaptured()

	finalHeaders := make(map[string][]string, len(w.headers))
	for key, values := range w.headers {
		headerValues := make([]string, len(values))
		copy(headerValues, values)
		finalHeaders[key] = headerValues
	}

	return finalHeaders
}

func (w *ResponseWriterWrapper) extractAPIRequest(c *gin.Context) []byte {
	apiRequest, isExist := c.Get("API_REQUEST")
	if !isExist {
		return nil
	}
	data, ok := apiRequest.([]byte)
	if !ok || len(data) == 0 {
		return nil
	}
	return data
}

func (w *ResponseWriterWrapper) extractDeferredAPIRequest(c *gin.Context) []byte {
	if w != nil && w.deferredAPICapture != nil && w.deferredAPICapture.HasRequests() {
		return w.deferredAPICapture.RenderAPIRequests()
	}
	if c == nil {
		return nil
	}
	if value, exists := c.Get(logging.DeferredAPIResponseContextKey); exists {
		if capture, ok := value.(*logging.DeferredAPICapture); ok && capture != nil && capture.HasRequests() {
			return capture.RenderAPIRequests()
		}
	}
	value, exists := c.Get(logging.DeferredAPIRequestContextKey)
	if !exists {
		return nil
	}
	requests, ok := value.([]logging.DeferredAPIRequest)
	if !ok || len(requests) == 0 {
		return nil
	}
	var body bytes.Buffer
	for _, buildRequest := range requests {
		if buildRequest == nil {
			continue
		}
		body.Write(buildRequest())
	}
	return body.Bytes()
}

func (w *ResponseWriterWrapper) extractDeferredAPIResponse(c *gin.Context) []byte {
	if w != nil && w.deferredAPICapture != nil {
		if !w.deferredAPICapture.HasPayload() {
			return nil
		}
		return w.deferredAPICapture.RenderAPIResponse()
	}
	if c == nil {
		return nil
	}
	value, exists := c.Get(logging.DeferredAPIResponseContextKey)
	if !exists {
		return nil
	}
	deferred, ok := value.(logging.DeferredAPIResponse)
	if !ok || deferred == nil || !deferred.HasPayload() {
		return nil
	}
	return deferred.RenderAPIResponse()
}

func (w *ResponseWriterWrapper) closeDeferredAPICapture(c *gin.Context) {
	if w != nil && w.deferredAPICapture != nil {
		w.deferredAPICapture.Close()
	}
	if c == nil {
		return
	}
	if value, exists := c.Get(logging.DeferredAPIResponseContextKey); exists {
		if closer, ok := value.(interface{ Close() }); ok && closer != nil {
			closer.Close()
		}
	}
}

func (w *ResponseWriterWrapper) extractAPIResponse(c *gin.Context) []byte {
	apiResponse, isExist := c.Get("API_RESPONSE")
	if !isExist {
		return nil
	}
	data, ok := apiResponse.([]byte)
	if !ok || len(data) == 0 {
		return nil
	}
	return data
}

func (w *ResponseWriterWrapper) extractAPIRequestSource(c *gin.Context) *logging.FileBodySource {
	return extractFileBodySource(c, logging.APIRequestSourceContextKey)
}

func (w *ResponseWriterWrapper) extractAPIResponseSource(c *gin.Context) *logging.FileBodySource {
	return extractFileBodySource(c, logging.APIResponseSourceContextKey)
}

func (w *ResponseWriterWrapper) extractAPIWebsocketTimeline(c *gin.Context) []byte {
	apiTimeline, isExist := c.Get("API_WEBSOCKET_TIMELINE")
	if !isExist {
		return nil
	}
	data, ok := apiTimeline.([]byte)
	if !ok || len(data) == 0 {
		return nil
	}
	return bytes.Clone(data)
}

func (w *ResponseWriterWrapper) extractAPIWebsocketTimelineSource(c *gin.Context) *logging.FileBodySource {
	return extractFileBodySource(c, logging.APIWebsocketTimelineSourceContextKey)
}

func (w *ResponseWriterWrapper) extractAPIResponseTimestamp(c *gin.Context) time.Time {
	ts, isExist := c.Get("API_RESPONSE_TIMESTAMP")
	if !isExist {
		return time.Time{}
	}
	if t, ok := ts.(time.Time); ok {
		return t
	}
	return time.Time{}
}

func (w *ResponseWriterWrapper) extractRequestBody(c *gin.Context) ([]byte, error) {
	body, marker, errCapture := w.requestBodyForLog(c)
	return appendRequestBodyMarker(body, marker), errCapture
}

func (w *ResponseWriterWrapper) requestBodyForLog(c *gin.Context) ([]byte, string, error) {
	override := extractBodyOverride(c, requestBodyOverrideContextKey)
	if w.requestInfo == nil {
		return override, "", nil
	}
	info := w.requestInfo
	body := info.Body
	if len(override) > 0 {
		body = override
	}
	if info.bodyReadEagerly || info.bodyReadErr != nil {
		marker := info.eagerCaptureMarker
		if info.bodyReadErr != nil {
			if marker != "" {
				marker += "\n"
			}
			marker += requestBodyReadFailedMarker
		}
		return body, marker, info.eagerCaptureErr
	}
	capture := info.deferredBodyCapture
	if capture == nil || capture.skipCapture || (len(body) > 0 && capture.readErr == nil && capture.isComplete() && !capture.truncated && capture.captureErr == nil) {
		return body, "", nil
	}
	captured, marker, errRead := capture.Bytes()
	if len(body) == 0 {
		body = decodeCapturedRequestBodyForLogWithLimit(captured, w.requestContentEncoding(), maxDeferredErrorRequestBodyBytes)
	}
	return body, marker, errRead
}

func (w *ResponseWriterWrapper) requestContentEncoding() string {
	for key, values := range w.requestInfo.Headers {
		if strings.EqualFold(key, "Content-Encoding") && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func appendRequestBodyMarker(body []byte, marker string) []byte {
	if marker == "" {
		return body
	}
	if len(body) > 0 && !bytes.HasSuffix(body, []byte("\n")) {
		body = append(body, '\n')
	}
	return append(body, marker...)
}

func (w *ResponseWriterWrapper) extractResponseBody(c *gin.Context) []byte {
	if body := extractBodyOverride(c, responseBodyOverrideContextKey); len(body) > 0 {
		return body
	}
	if w.body == nil || w.body.Len() == 0 {
		return nil
	}
	return bytes.Clone(w.body.Bytes())
}

func (w *ResponseWriterWrapper) extractWebsocketTimeline(c *gin.Context) []byte {
	return extractBodyOverride(c, websocketTimelineOverrideContextKey)
}

func (w *ResponseWriterWrapper) extractWebsocketTimelineSource(c *gin.Context) *logging.FileBodySource {
	return extractFileBodySource(c, logging.WebsocketTimelineSourceContextKey)
}

func extractFileBodySource(c *gin.Context, key string) *logging.FileBodySource {
	if c == nil {
		return nil
	}
	value, exists := c.Get(key)
	if !exists {
		return nil
	}
	source, ok := value.(*logging.FileBodySource)
	if !ok || source == nil {
		return nil
	}
	return source
}

func extractBodyOverride(c *gin.Context, key string) []byte {
	if c == nil {
		return nil
	}
	bodyOverride, isExist := c.Get(key)
	if !isExist {
		return nil
	}
	switch value := bodyOverride.(type) {
	case []byte:
		if len(value) > 0 {
			return bytes.Clone(value)
		}
	case string:
		if strings.TrimSpace(value) != "" {
			return []byte(value)
		}
	}
	return nil
}

func (w *ResponseWriterWrapper) logRequest(requestBody []byte, statusCode int, headers map[string][]string, body, websocketTimeline []byte, websocketTimelineSource *logging.FileBodySource, apiRequestBody []byte, apiRequestSource *logging.FileBodySource, apiResponseBody []byte, apiResponseSource *logging.FileBodySource, apiWebsocketTimeline []byte, apiWebsocketTimelineSource *logging.FileBodySource, apiResponseTimestamp time.Time, apiResponseErrors []*interfaces.ErrorMessage, forceLog, incomplete bool) error {
	if w.requestInfo == nil {
		return nil
	}

	if loggerWithAllSources, ok := w.logger.(interface {
		LogRequestWithOptionsAndAllSources(string, string, map[string][]string, []byte, int, map[string][]string, []byte, []byte, *logging.FileBodySource, []byte, *logging.FileBodySource, []byte, *logging.FileBodySource, []byte, *logging.FileBodySource, []*interfaces.ErrorMessage, bool, string, time.Time, time.Time) error
	}); ok {
		writeLog := loggerWithAllSources.LogRequestWithOptionsAndAllSources
		if incompleteLogger, ok := w.logger.(interface {
			LogIncompleteRequestWithOptionsAndAllSources(string, string, map[string][]string, []byte, int, map[string][]string, []byte, []byte, *logging.FileBodySource, []byte, *logging.FileBodySource, []byte, *logging.FileBodySource, []byte, *logging.FileBodySource, []*interfaces.ErrorMessage, bool, string, time.Time, time.Time) error
		}); incomplete && ok {
			writeLog = incompleteLogger.LogIncompleteRequestWithOptionsAndAllSources
		}
		return writeLog(
			w.requestInfo.URL,
			w.requestInfo.Method,
			w.requestInfo.Headers,
			requestBody,
			statusCode,
			headers,
			body,
			websocketTimeline,
			websocketTimelineSource,
			apiRequestBody,
			apiRequestSource,
			apiResponseBody,
			apiResponseSource,
			apiWebsocketTimeline,
			apiWebsocketTimelineSource,
			apiResponseErrors,
			forceLog,
			w.requestInfo.RequestID,
			w.requestInfo.Timestamp,
			apiResponseTimestamp,
		)
	}

	if loggerWithSources, ok := w.logger.(interface {
		LogRequestWithOptionsAndSources(string, string, map[string][]string, []byte, int, map[string][]string, []byte, []byte, *logging.FileBodySource, []byte, []byte, []byte, *logging.FileBodySource, []*interfaces.ErrorMessage, bool, string, time.Time, time.Time) error
	}); ok {
		var errMerge error
		apiRequestBody, errMerge = mergeFileBodySource(apiRequestBody, apiRequestSource)
		if errMerge != nil {
			return errMerge
		}
		apiResponseBody, errMerge = mergeFileBodySource(apiResponseBody, apiResponseSource)
		if errMerge != nil {
			return errMerge
		}
		return loggerWithSources.LogRequestWithOptionsAndSources(
			w.requestInfo.URL,
			w.requestInfo.Method,
			w.requestInfo.Headers,
			requestBody,
			statusCode,
			headers,
			body,
			websocketTimeline,
			websocketTimelineSource,
			apiRequestBody,
			apiResponseBody,
			apiWebsocketTimeline,
			apiWebsocketTimelineSource,
			apiResponseErrors,
			forceLog,
			w.requestInfo.RequestID,
			w.requestInfo.Timestamp,
			apiResponseTimestamp,
		)
	}

	var errMerge error
	websocketTimeline, errMerge = mergeFileBodySource(websocketTimeline, websocketTimelineSource)
	if errMerge != nil {
		return errMerge
	}
	apiRequestBody, errMerge = mergeFileBodySource(apiRequestBody, apiRequestSource)
	if errMerge != nil {
		return errMerge
	}
	apiResponseBody, errMerge = mergeFileBodySource(apiResponseBody, apiResponseSource)
	if errMerge != nil {
		return errMerge
	}
	apiWebsocketTimeline, errMerge = mergeFileBodySource(apiWebsocketTimeline, apiWebsocketTimelineSource)
	if errMerge != nil {
		return errMerge
	}

	if loggerWithOptions, ok := w.logger.(interface {
		LogRequestWithOptions(string, string, map[string][]string, []byte, int, map[string][]string, []byte, []byte, []byte, []byte, []byte, []*interfaces.ErrorMessage, bool, string, time.Time, time.Time) error
	}); ok {
		return loggerWithOptions.LogRequestWithOptions(
			w.requestInfo.URL,
			w.requestInfo.Method,
			w.requestInfo.Headers,
			requestBody,
			statusCode,
			headers,
			body,
			websocketTimeline,
			apiRequestBody,
			apiResponseBody,
			apiWebsocketTimeline,
			apiResponseErrors,
			forceLog,
			w.requestInfo.RequestID,
			w.requestInfo.Timestamp,
			apiResponseTimestamp,
		)
	}

	return w.logger.LogRequest(
		w.requestInfo.URL,
		w.requestInfo.Method,
		w.requestInfo.Headers,
		requestBody,
		statusCode,
		headers,
		body,
		websocketTimeline,
		apiRequestBody,
		apiResponseBody,
		apiWebsocketTimeline,
		apiResponseErrors,
		w.requestInfo.RequestID,
		w.requestInfo.Timestamp,
		apiResponseTimestamp,
	)
}

func mergeFileBodySource(payload []byte, source *logging.FileBodySource) ([]byte, error) {
	if source == nil {
		return payload, nil
	}
	if !source.HasPayload() {
		return payload, nil
	}
	var buf bytes.Buffer
	if len(payload) > 0 {
		buf.Write(payload)
		if !bytes.HasSuffix(payload, []byte("\n")) {
			buf.WriteByte('\n')
		}
		buf.WriteByte('\n')
	}
	if _, errWrite := source.WriteTo(&buf); errWrite != nil {
		return nil, errWrite
	}
	return buf.Bytes(), nil
}

func (w *ResponseWriterWrapper) discardStreamingLogWriter() error {
	if w == nil || w.streamWriter == nil {
		return nil
	}
	w.drainStreamingChunks()
	streamWriter := w.streamWriter
	w.streamWriter = nil
	if discarder, ok := streamWriter.(interface{ Discard() error }); ok {
		return discarder.Discard()
	}
	w.reportStreamLogDrops(streamWriter)
	return streamWriter.Close()
}

func (w *ResponseWriterWrapper) reportStreamLogDrops(streamWriter logging.StreamingLogWriter) {
	chunks, byteCount := w.streamLogDrops.Counts()
	if chunks == 0 {
		return
	}
	if writer, ok := streamWriter.(logging.StreamingLogDropReporter); ok {
		writer.RecordDroppedChunks(chunks, byteCount)
		return
	}
	requestID := ""
	if w.requestInfo != nil {
		requestID = w.requestInfo.RequestID
	}
	log.WithFields(log.Fields{
		"request_id":     requestID,
		"dropped_chunks": chunks,
		"dropped_bytes":  byteCount,
	}).Warn("streaming request log omitted response chunks; custom writer lacks StreamingLogDropReporter")
}

func cleanupFileBodySources(sources ...*logging.FileBodySource) {
	for _, source := range sources {
		if source == nil {
			continue
		}
		if errCleanup := source.Cleanup(); errCleanup != nil {
			log.WithError(errCleanup).Warn("failed to clean up log part files")
		}
	}
}

func isClientCancellationErrorMessage(errMsg *interfaces.ErrorMessage) bool {
	if errMsg == nil {
		return true
	}
	return clienterror.IsClientCancellation(errMsg.StatusCode, errMsg.Error)
}

func hasActionableAPIResponseErrors(apiErrors []*interfaces.ErrorMessage) bool {
	for _, err := range apiErrors {
		if !isClientCancellationErrorMessage(err) {
			return true
		}
	}
	return false
}

func extractAPIResponseErrors(c *gin.Context) []*interfaces.ErrorMessage {
	if c == nil {
		return nil
	}
	if apiResponseError, exists := c.Get("API_RESPONSE_ERROR"); exists {
		if apiErrors, ok := apiResponseError.([]*interfaces.ErrorMessage); ok {
			return apiErrors
		}
	}
	return nil
}

func actionableAPIResponseErrorStatus(apiErrors []*interfaces.ErrorMessage) int {
	for i := len(apiErrors) - 1; i >= 0; i-- {
		errMsg := apiErrors[i]
		if isClientCancellationErrorMessage(errMsg) {
			continue
		}
		if errMsg.StatusCode >= http.StatusBadRequest && errMsg.StatusCode != clienterror.StatusClientClosedRequest {
			return errMsg.StatusCode
		}
		if status := clienterror.HTTPStatusFromError(errMsg.Error); status >= http.StatusBadRequest && status != clienterror.StatusClientClosedRequest {
			return status
		}
	}
	return 0
}

func isContextCanceled(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	ctx := c.Request.Context()
	return ctx != nil && errors.Is(ctx.Err(), context.Canceled)
}

func isUnroutedNotFound(c *gin.Context, statusCode int, apiErrors []*interfaces.ErrorMessage) bool {
	if statusCode != http.StatusNotFound {
		return false
	}
	if hasActionableAPIResponseErrors(apiErrors) {
		return false
	}
	if c == nil || c.FullPath() != "" {
		return false
	}
	if hasRecordedUpstreamActivity(c) {
		return false
	}
	return true
}

func hasRecordedUpstreamActivity(c *gin.Context) bool {
	if c == nil {
		return false
	}
	for _, key := range []string{"API_REQUEST", "API_RESPONSE", "API_WEBSOCKET_TIMELINE"} {
		if value, exists := c.Get(key); exists {
			if data, ok := value.([]byte); ok && len(data) > 0 {
				return true
			}
		}
	}
	if value, exists := c.Get(logging.DeferredAPIRequestContextKey); exists {
		if requests, ok := value.([]logging.DeferredAPIRequest); ok && len(requests) > 0 {
			return true
		}
	}
	if value, exists := c.Get(logging.DeferredAPIResponseContextKey); exists {
		if capture, ok := value.(*logging.DeferredAPICapture); ok && capture != nil && capture.HasRequests() {
			return true
		}
		if response, ok := value.(logging.DeferredAPIResponse); ok && response != nil && response.HasPayload() {
			return true
		}
	}
	for _, key := range []string{
		logging.APIRequestSourceContextKey,
		logging.APIResponseSourceContextKey,
		logging.APIWebsocketTimelineSourceContextKey,
	} {
		if source := extractFileBodySource(c, key); source != nil && source.HasPayload() {
			return true
		}
	}
	return false
}

func hasActionableError(c *gin.Context, statusCode int, apiErrors []*interfaces.ErrorMessage) bool {
	if hasActionableAPIResponseErrors(apiErrors) {
		return true
	}
	if statusCode == clienterror.StatusClientClosedRequest {
		return false
	}
	if isUnroutedNotFound(c, statusCode, apiErrors) {
		return false
	}
	if isContextCanceled(c) && statusCode < http.StatusBadRequest {
		return false
	}
	return statusCode >= http.StatusBadRequest
}
