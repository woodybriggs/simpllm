package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/woodybriggs/simpllm/internal/config"
	"github.com/woodybriggs/simpllm/internal/proxy"
)

const testTimeout = 300 * time.Millisecond

// startTimeoutProxy runs a proxy with a short request timeout in front of an
// upstream served by handler. It returns the proxy URL and a channel that
// receives once the upstream sees its request cancelled.
func startTimeoutProxy(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (string, <-chan struct{}) {
	t.Helper()

	cancelled := make(chan struct{}, 1)
	mock := newMock(func(w http.ResponseWriter, r *http.Request) {
		// net/http only watches for a closed connection (and so cancels
		// r.Context) once the request body has been fully read.
		io.Copy(io.Discard, r.Body)
		handler(w, r)
		<-r.Context().Done() // hang until the proxy gives up
		cancelled <- struct{}{}
	})
	addr, err := mock.Start()
	if err != nil {
		t.Fatalf("start mock: %v", err)
	}
	t.Cleanup(mock.Close)

	cfgJSON := `{
		"listen": {"http": "127.0.0.1:0"},
		"models": [{
			"name": "slow-model",
			"upstreams": [{
				"url": "http://` + addr + `/v1/chat/completions",
				"wire_format": "openai/chat/completions"
			}]
		}]
	}`
	cfg, err := config.ParseBytes([]byte(cfgJSON))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	srv := proxy.NewServer(cfg)
	srv.SetRequestTimeout(testTimeout)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go http.Serve(ln, srv)
	t.Cleanup(func() { ln.Close() })

	return fmt.Sprintf("http://%s", ln.Addr().String()), cancelled
}

func waitCancelled(t *testing.T, cancelled <-chan struct{}) {
	t.Helper()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream request was never cancelled")
	}
}

func postJSON(t *testing.T, url string, body map[string]any) *http.Response {
	t.Helper()
	data, _ := json.Marshal(body)
	// A fresh transport per request, so a dropped connection can't be
	// confused with pooling behaviour.
	client := &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
	resp, err := client.Post(url, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	return resp
}

func TestTimeout_NonStreamReturns504AndCloses(t *testing.T) {
	proxyURL, cancelled := startTimeoutProxy(t, func(w http.ResponseWriter, r *http.Request) {})

	start := time.Now()
	resp := postJSON(t, proxyURL+"/v1/chat/completions", map[string]any{
		"model":    "slow-model",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("expected 504, got %d: %s", resp.StatusCode, body)
	}
	if !resp.Close {
		t.Error("expected the proxy to close the client connection (Connection: close)")
	}
	if elapsed := time.Since(start); elapsed < testTimeout {
		t.Errorf("responded after %s, before the %s timeout", elapsed, testTimeout)
	}
	waitCancelled(t, cancelled)
}

func TestTimeout_StreamBeforeHeadersReturns504(t *testing.T) {
	proxyURL, cancelled := startTimeoutProxy(t, func(w http.ResponseWriter, r *http.Request) {})

	resp := postJSON(t, proxyURL+"/v1/chat/completions", map[string]any{
		"model":    "slow-model",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("expected 504, got %d: %s", resp.StatusCode, body)
	}
	waitCancelled(t, cancelled)
}

func TestTimeout_MidStreamDropsConnection(t *testing.T) {
	// One chunk arrives, then the upstream goes silent.
	sendOneChunk := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
	}

	cases := []struct {
		name string
		path string
		body map[string]any
	}{
		{
			name: "passthrough",
			path: "/v1/chat/completions",
			body: map[string]any{
				"model":    "slow-model",
				"stream":   true,
				"messages": []map[string]any{{"role": "user", "content": "hi"}},
			},
		},
		{
			name: "translated",
			path: "/v1/messages",
			body: map[string]any{
				"model":      "slow-model",
				"stream":     true,
				"max_tokens": 100,
				"messages":   []map[string]any{{"role": "user", "content": "hi"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxyURL, cancelled := startTimeoutProxy(t, sendOneChunk)

			resp := postJSON(t, proxyURL+tc.path, tc.body)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("expected 200 stream start, got %d", resp.StatusCode)
			}

			got, err := io.ReadAll(resp.Body)
			if err == nil {
				t.Fatalf("expected the stream to end with a read error, got clean EOF; body:\n%s", got)
			}
			if !strings.Contains(string(got), "partial") {
				t.Errorf("expected the chunk sent before the timeout to reach the client; body:\n%s", got)
			}
			if strings.Contains(string(got), "[DONE]") {
				t.Errorf("a timed-out stream must not end with [DONE]; body:\n%s", got)
			}
			waitCancelled(t, cancelled)
		})
	}
}
