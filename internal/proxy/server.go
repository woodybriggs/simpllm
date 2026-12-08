package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/woodybriggs/simpllm/internal/upstream"
	"github.com/woodybriggs/simpllm/internal/config"
	"github.com/woodybriggs/simpllm/internal/formats"
)

// DefaultRequestTimeout bounds one upstream request from start to the last
// byte of its response, streamed or not.
const DefaultRequestTimeout = 10 * time.Minute

// Server is the main proxy server.
type Server struct {
	cfg            *config.Config
	client         *upstream.Client
	mux            *http.ServeMux
	requestTimeout time.Duration

	preTranslation  MiddlewareChain
	postCanonical   MiddlewareChain
	postTranslation MiddlewareChain
	streamEvent     StreamMiddlewareChain
}

// NewServer creates a new proxy server.
func NewServer(cfg *config.Config) *Server {
	s := &Server{
		cfg:            cfg,
		client:         upstream.NewClient(),
		mux:            http.NewServeMux(),
		requestTimeout: DefaultRequestTimeout,
	}
	s.routes()
	return s
}

// SetRequestTimeout changes how long an upstream request may run before it is
// cancelled and the client's connection is closed. d <= 0 means no limit.
func (s *Server) SetRequestTimeout(d time.Duration) { s.requestTimeout = d }

// upstreamContext returns the context an upstream request runs under: it ends
// when the client goes away or when the request timeout passes.
func (s *Server) upstreamContext(r *http.Request) (context.Context, context.CancelFunc) {
	if s.requestTimeout <= 0 {
		return context.WithCancel(r.Context())
	}
	return context.WithTimeout(r.Context(), s.requestTimeout)
}

// timedOut reports whether ctx ended because the request timeout passed.
func timedOut(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.DeadlineExceeded)
}

// timeoutError answers a request whose upstream call ran out of time, before
// any of the response was sent: 504, and the connection is closed so the
// client starts its retry on a fresh one.
func (s *Server) timeoutError(w http.ResponseWriter, upstreamURL string) {
	log.Printf("upstream timeout %s: no complete response after %s; closing client request", upstreamURL, s.requestTimeout)
	w.Header().Set("Connection", "close")
	s.error(w, http.StatusGatewayTimeout, fmt.Sprintf("upstream did not respond within %s; retry the request", s.requestTimeout))
}

// abortStream ends a streamed response whose upstream failed part-way. The
// status line is already sent, so the only honest signal left is to drop the
// connection: the client sees a truncated response (not a clean [DONE]) and
// can retry. http.ErrAbortHandler makes net/http close it without a stack trace.
func (s *Server) abortStream(upstreamURL string, uctx context.Context, err error) {
	if timedOut(uctx) {
		log.Printf("upstream timeout %s: stream still running after %s; closing client connection", upstreamURL, s.requestTimeout)
	} else {
		log.Printf("upstream stream error %s: %v; closing client connection", upstreamURL, err)
	}
	panic(http.ErrAbortHandler)
}

func (s *Server) UsePreTranslation(mw ...Middleware)  { s.preTranslation = append(s.preTranslation, mw...) }
func (s *Server) UsePostCanonical(mw ...Middleware)    { s.postCanonical = append(s.postCanonical, mw...) }
func (s *Server) UsePostTranslation(mw ...Middleware)  { s.postTranslation = append(s.postTranslation, mw...) }
func (s *Server) UseStreamEvent(mw ...StreamMiddleware) { s.streamEvent = append(s.streamEvent, mw...) }

func (s *Server) routes() {
	s.mux.HandleFunc("/v1/chat/completions", s.handleChat)
	s.mux.HandleFunc("/v1/embeddings", s.handleEmbed)
	s.mux.HandleFunc("/v1/images/generations", s.handleImage)
	s.mux.HandleFunc("/v1/responses", s.handleResponses)
	s.mux.HandleFunc("/v1/messages", s.handleMessages)
	s.mux.HandleFunc("/v1/systemone", s.handleSystemOne)
	s.mux.HandleFunc("/health", s.handleHealth)
	s.mux.HandleFunc("/v1/models", s.handleModels)
	s.mux.HandleFunc("/v1/models/{model...}", s.handleModelDetail)
}

// statusRecorder wraps http.ResponseWriter to capture the status code.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	s.mux.ServeHTTP(rec, r)
	if rec.status >= 400 {
		log.Printf("ERROR %s %s -> %d", r.Method, r.URL.Path, rec.status)
	}
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.error(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	var probe struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		s.error(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	s.proxy(w, r, body, probe.Model, formats.WireOpenAIChatCompletions, probe.Stream)
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.error(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	var probe struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		s.error(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	s.proxy(w, r, body, probe.Model, formats.WireAnthropicMessages, probe.Stream)
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.error(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	var probe struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		s.error(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	s.proxy(w, r, body, probe.Model, formats.WireOpenAIResponses, probe.Stream)
}

func (s *Server) handleSystemOne(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.error(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	model, err := formats.ParseSystemOne(body)
	if err != nil {
		s.error(w, http.StatusBadRequest, err.Error())
		return
	}
	s.proxyPassthrough(w, r, body, model, formats.WireSystemOne)
}

func (s *Server) handleEmbed(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.error(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		s.error(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	s.proxyPassthrough(w, r, body, probe.Model, formats.WireOpenAIChatCompletions)
}

func (s *Server) handleImage(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.error(w, http.StatusBadRequest, "failed to read request body")
		return
	}
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		s.error(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	s.proxyPassthrough(w, r, body, probe.Model, formats.WireOpenAIChatCompletions)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	models := make([]map[string]string, 0, len(s.cfg.Models))
	for _, m := range s.cfg.Models {
		models = append(models, map[string]string{
			"id": m.Name, "object": "model", "owned_by": "proxy",
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": models})
}

func (s *Server) handleModelDetail(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("model")
	m := s.cfg.FindModel(name)
	if m == nil {
		s.error(w, http.StatusNotFound, fmt.Sprintf("model %q not found", name))
		return
	}

	resp := map[string]any{
		"name": m.Name,
	}
	if len(m.Upstreams) > 0 {
		resp["wire_format"] = m.Upstreams[0].WireFormat
	}
	if cw, ok := m.Metadata["context_window"]; ok {
		resp["context_window"] = cw
	}
	if len(m.Metadata) > 0 {
		resp["metadata"] = m.Metadata
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) proxy(w http.ResponseWriter, r *http.Request, body []byte, model string, downstreamFormat formats.WireFormat, stream bool) {
	m := s.cfg.FindModel(model)
	if m == nil {
		s.error(w, http.StatusNotFound, fmt.Sprintf("model %q not found", model))
		return
	}

	uref := m.Upstreams[0]
	uurl, headers, ufmt, err := s.resolveUpstream(uref, m)
	if err != nil {
		s.error(w, http.StatusInternalServerError, err.Error())
		return
	}

	ctx := &Context{
		Body:             body,
		DownstreamFormat: downstreamFormat,
		Model:            model,
		Stream:           stream,
		UpstreamFormat:   ufmt,
		UpstreamURL:      uurl,
		Metadata:         make(map[string]any),
	}
	if err := s.preTranslation.Run(ctx); err != nil {
		s.error(w, http.StatusBadRequest, err.Error())
		return
	}
	if ctx.ShortCircuit {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(ctx.StatusCode)
		w.Write(ctx.ResponseBody)
		return
	}
	body = ctx.Body

	chatReq, err := formats.ParseToCanonical(body, downstreamFormat)
	if err != nil {
		s.error(w, http.StatusBadRequest, fmt.Sprintf("parse error: %v", err))
		return
	}

	if m.Rewrite != nil {
		if newModel, ok := m.Rewrite[uurl]; ok {
			chatReq.Model = newModel
		}
	}

	ctx.ChatRequest = chatReq
	if err := s.postCanonical.Run(ctx); err != nil {
		s.error(w, http.StatusBadRequest, err.Error())
		return
	}
	if ctx.ShortCircuit {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(ctx.StatusCode)
		w.Write(ctx.ResponseBody)
		return
	}

	reqBody, err := formats.FormatFromCanonical(chatReq, ufmt)
	if err != nil {
		s.error(w, http.StatusBadRequest, fmt.Sprintf("format error: %v", err))
		return
	}

	ureq := &upstream.Request{
		Model:          model,
		Body:           reqBody,
		WireFormat:     downstreamFormat,
		Stream:         stream,
		Upstream:       uref,
		UpstreamURL:    uurl,
		Headers:        headers,
		IncomingHeader: r.Header,
		UpstreamFmt:    ufmt,
	}

	uctx, cancel := s.upstreamContext(r)
	defer cancel()

	if stream {
		s.proxyStream(w, uctx, ureq, ufmt, downstreamFormat, ctx)
		return
	}

	resp, err := s.client.Do(uctx, ureq)
	if err != nil {
		if timedOut(uctx) {
			s.timeoutError(w, uurl)
			return
		}
		log.Printf("upstream error %s: %v", uurl, err)
		s.error(w, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", err))
		return
	}

	respBody, err := formats.TranslateResponse(resp.Body, ufmt, downstreamFormat)
	if err != nil {
		log.Printf("response translation error %s: %v", uurl, err)
		s.error(w, http.StatusBadGateway, fmt.Sprintf("response translation error: %v", err))
		return
	}

	ctx.Response = nil
	ctx.ResponseBody = respBody
	ctx.StatusCode = resp.StatusCode
	if err := s.postTranslation.Run(ctx); err != nil {
		s.error(w, http.StatusBadRequest, err.Error())
		return
	}
	if ctx.ShortCircuit {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(ctx.StatusCode)
		w.Write(ctx.ResponseBody)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(ctx.StatusCode)
	w.Write(ctx.ResponseBody)
}

func (s *Server) proxyStream(w http.ResponseWriter, uctx context.Context, ureq *upstream.Request, upstreamFmt, downstreamFmt formats.WireFormat, ctx *Context) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.error(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	body, statusCode, err := s.client.DoStreamRaw(uctx, ureq)
	if err != nil {
		if timedOut(uctx) {
			s.timeoutError(w, ureq.UpstreamURL)
			return
		}
		if ue, ok := err.(*upstream.UpstreamError); ok {
			log.Printf("upstream error %s: %s", ureq.UpstreamURL, ue.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(ue.StatusCode)
			w.Write(ue.Body)
			return
		}
		log.Printf("upstream stream error %s: %v", ureq.UpstreamURL, err)
		s.error(w, http.StatusBadGateway, fmt.Sprintf("upstream stream error: %v", err))
		return
	}
	defer body.Close()

	w.WriteHeader(statusCode)

	if len(s.streamEvent) > 0 || upstreamFmt != downstreamFmt {
		err = s.translateStream(body, w, flusher, upstreamFmt, downstreamFmt, ctx)
	} else {
		err = s.passthroughStream(body, w, flusher)
	}
	if err != nil {
		s.abortStream(ureq.UpstreamURL, uctx, err)
	}
}

// translateStream relays body to w, translating each event. It returns the
// upstream read error, if any, without writing the closing [DONE]: the caller
// must then abort the response rather than end it as if it were complete.
func (s *Server) translateStream(body io.Reader, w http.ResponseWriter, flusher http.Flusher, upstreamFmt, downstreamFmt formats.WireFormat, reqCtx *Context) error {
	scanner := formats.NewSSEScanner(body)
	meta := reqCtx.Metadata
	if meta == nil {
		meta = make(map[string]any)
	}

	for {
		eventType, data, err := scanner.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		var event *formats.StreamEvent
		switch upstreamFmt {
		case formats.WireOpenAIChatCompletions:
			event, err = formats.ParseOpenAIStreamChunk(data)
		case formats.WireAnthropicMessages:
			event, err = formats.ParseAnthropicStreamEvent(eventType, data)
		case formats.WireGeminiGenerateContent:
			event, err = formats.ParseGeminiStreamEvent(data)
		default:
			if eventType != "" {
				fmt.Fprintf(w, "event: %s\n", eventType)
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
			continue
		}
		if err != nil || event == nil || event.Type == "" {
			continue
		}
		if event.Type == "openai_keepalive" || event.Type == "content_block_start" || event.Type == "content_block_stop" || event.Type == "ping" {
			continue
		}

		sctx := &StreamContext{Event: event, Metadata: meta}
		if err := s.streamEvent.Run(sctx); err != nil {
			log.Printf("stream middleware error: %v", err)
			break
		}
		if sctx.Skip {
			continue
		}

		var output string
		switch downstreamFmt {
		case formats.WireOpenAIChatCompletions:
			output = formats.FormatOpenAIStreamEvent(event)
		case formats.WireAnthropicMessages:
			output = formats.FormatAnthropicStreamEvent(event)
		case formats.WireGeminiGenerateContent:
			output = formats.FormatGeminiStreamEvent(event)
		default:
			continue
		}

		if output != "" {
			fmt.Fprint(w, output)
			flusher.Flush()
		}

		if sctx.Close {
			break
		}
	}

	fmt.Fprintf(w, "data: [DONE]\n\n")
	flusher.Flush()
	return nil
}

// passthroughStream relays body to w unchanged; read errors are returned as
// for translateStream.
func (s *Server) passthroughStream(body io.Reader, w http.ResponseWriter, flusher http.Flusher) error {
	scanner := formats.NewSSEScanner(body)
	for {
		eventType, data, err := scanner.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if eventType != "" {
			fmt.Fprintf(w, "event: %s\n", eventType)
		}
		fmt.Fprintf(w, "data: %s\n\n", string(data))
		flusher.Flush()
	}
	fmt.Fprintf(w, "data: [DONE]\n\n")
	flusher.Flush()
	return nil
}

func (s *Server) proxyPassthrough(w http.ResponseWriter, r *http.Request, body []byte, model string, format formats.WireFormat) {
	m := s.cfg.FindModel(model)
	if m == nil {
		s.error(w, http.StatusNotFound, fmt.Sprintf("model %q not found", model))
		return
	}

	uref := m.Upstreams[0]
	uurl, headers, _, err := s.resolveUpstream(uref, m)
	if err != nil {
		s.error(w, http.StatusInternalServerError, err.Error())
		return
	}

	ureq := &upstream.Request{
		Model:          model,
		Body:           body,
		WireFormat:     format,
		Upstream:       uref,
		UpstreamURL:    uurl,
		Headers:        headers,
		IncomingHeader: r.Header,
		UpstreamFmt:    format,
	}

	uctx, cancel := s.upstreamContext(r)
	defer cancel()

	resp, err := s.client.Do(uctx, ureq)
	if err != nil {
		if timedOut(uctx) {
			s.timeoutError(w, uurl)
			return
		}
		log.Printf("upstream error %s: %v", uurl, err)
		s.error(w, http.StatusBadGateway, fmt.Sprintf("upstream error: %v", err))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	w.Write(resp.Body)
}

func (s *Server) resolveUpstream(ref config.UpstreamRef, model *config.ModelConfig) (url string, headers []config.HeaderEntry, format formats.WireFormat, err error) {
	if ref.URL != "" {
		url = ref.URL
		headers, err = config.ParseHeaders(ref.Headers)
		if err != nil {
			return "", nil, "", fmt.Errorf("parsing headers: %w", err)
		}
		format = formats.WireFormat(ref.WireFormat)
		return url, headers, format, nil
	}
	return "", nil, "", fmt.Errorf("upstream %q: url is required", ref.Name)
}

func (s *Server) error(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "proxy_error",
			"code":    code,
		},
	})
}
