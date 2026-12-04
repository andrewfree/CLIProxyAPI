package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestForwardResponsesWebsocketDuplexDrainAfterTerminalIsIncomplete(t *testing.T) {
	for _, duplex := range []bool{false, true} {
		name := "non-duplex"
		if duplex {
			name = "duplex"
		}
		t.Run(name, func(t *testing.T) {
			data, drain, read, result := newResponsesWebsocketDrainForwardFixture(t, duplex)
			data <- []byte(`{"type":"response.created","response":{"id":"first"}}`)
			read("response.created")
			data <- []byte(`{"type":"response.completed","response":{"id":"first","output":[]}}`)
			read("response.completed")
			// A duplex executor may already have accepted a follow-up without
			// emitting response.created. A terminal event is not an idle proof.
			close(drain)
			select {
			case err := <-result:
				if duplex && !errors.Is(err, ErrResponsesWebsocketShutdown) {
					t.Fatalf("duplex shutdown = %v, want interrupted classification", err)
				}
				if !duplex && err != nil {
					t.Fatalf("completed non-duplex shutdown = %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("forwarder did not drain")
			}
		})
	}
}

func TestForwardResponsesWebsocketDuplexDrainKeepsGeneratingAfterRejection(t *testing.T) {
	for _, tc := range []struct {
		event   string
		payload string
	}{
		{"error", `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"followup_rejected","message":"follow-up rejected"}}`},
		{"response.failed", `{"type":"response.failed","response":{"id":"rejected-followup","status":"failed"}}`},
	} {
		t.Run(tc.event, func(t *testing.T) {
			data, drain, read, result := newResponsesWebsocketDrainForwardFixture(t, true)
			data <- []byte(`{"type":"response.created","response":{"id":"active"}}`)
			read("response.created")
			close(drain)
			data <- []byte(tc.payload)
			read(tc.event)
			data <- []byte(`{"type":"response.completed","response":{"id":"active","output":[]}}`)
			read("response.completed")
			select {
			case err := <-result:
				if !errors.Is(err, ErrResponsesWebsocketShutdown) {
					t.Fatalf("duplex shutdown = %v, want interrupted classification", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("forwarder did not drain after actual response completion")
			}
		})
	}
}

func newResponsesWebsocketDrainForwardFixture(t *testing.T, duplex bool) (chan []byte, chan struct{}, func(string), <-chan error) {
	t.Helper()
	data := make(chan []byte, 4)
	drain := make(chan struct{})
	result := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := responsesWebsocketUpgrader.Upgrade(w, r, nil)
		if err != nil {
			result <- err
			return
		}
		defer func() { _ = conn.Close() }()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = r.WithContext(WithResponsesWebsocketShutdown(ctx, drain))
		h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(nil, nil))
		_, _, _, _, err = h.forwardResponsesWebsocket(c, newResponsesWebsocketWriter(conn), func(...interface{}) {}, data, make(chan *interfaces.ErrorMessage), newInMemoryWebsocketTimelineLog(), "drain-test", responsesWebsocketForwardOptions{duplexStream: func() bool { return duplex }})
		result <- err
	}))
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		cancel()
		server.Close()
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	t.Cleanup(func() {
		cancel()
		_ = conn.Close()
		server.Close()
	})
	read := func(want string) {
		t.Helper()
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("read %s: %v", want, errRead)
		}
		if got := ojson.GetBytesNoCopy(payload, "type").String(); got != want {
			t.Fatalf("event = %q, want %q", got, want)
		}
	}
	return data, drain, read, result
}

type responsesWebsocketDrainCaptureExecutor struct {
	coreauth.ProviderExecutor
	finish   <-chan struct{}
	duplex   bool
	accepted chan struct{}
}

func (*responsesWebsocketDrainCaptureExecutor) Identifier() string { return "codex" }

func (e *responsesWebsocketDrainCaptureExecutor) ExecuteStream(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk)
	go func() {
		defer close(chunks)
		send := func(payload string) bool {
			select {
			case chunks <- coreexecutor.StreamChunk{Payload: []byte(payload)}:
				return true
			case <-ctx.Done():
				return false
			}
		}
		if !send(`{"type":"response.created","response":{"id":"active"}}`) {
			return
		}
		if e.duplex {
			if !send(`{"type":"response.completed","response":{"id":"active","output":[]}}`) {
				return
			}
			if e.accepted != nil {
				select {
				case <-coreexecutor.WebsocketInputFromContext(ctx):
					close(e.accepted)
				case <-ctx.Done():
					return
				}
			}
			<-ctx.Done()
			return
		}
		select {
		case <-e.finish:
			_ = send(`{"type":"response.completed","response":{"id":"active","output":[]}}`)
		case <-ctx.Done():
		}
	}()
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func TestResponsesWebsocketDrainCapturesDiscardedInput(t *testing.T) {
	for _, mode := range []string{"graceful", "queued", "during-drain", "duplex-idle", "duplex-accepted"} {
		t.Run(mode, func(t *testing.T) {
			drain := make(chan struct{})
			finish := make(chan struct{})
			defer func() {
				select {
				case <-finish:
				default:
					close(finish)
				}
			}()
			duplex := strings.HasPrefix(mode, "duplex-")
			cfg := &config.SDKConfig{RequestLog: true, CodexResponseSteering: duplex}
			manager := coreauth.NewManager(nil, nil, nil)
			executor := &responsesWebsocketDrainCaptureExecutor{finish: finish, duplex: duplex}
			if mode == "duplex-accepted" {
				executor.accepted = make(chan struct{})
			}
			manager.RegisterExecutor(executor)
			credential := &coreauth.Auth{ID: t.Name(), Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{"websockets": "true"}}
			if _, err := manager.Register(context.Background(), credential); err != nil {
				t.Fatal(err)
			}
			registry.GetGlobalRegistry().RegisterClient(credential.ID, credential.Provider, []*registry.ModelInfo{{ID: "drain-capture-model"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })
			h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(cfg, manager))
			logsDir := t.TempDir()
			finalized := make(chan struct{})
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Request = c.Request.WithContext(WithResponsesWebsocketShutdown(c.Request.Context(), drain))
				c.Next()
				close(finalized)
			})
			router.Use(middleware.RequestLoggingMiddleware(logging.NewFileRequestLogger(true, logsDir, "", 0)))
			router.GET("/v1/responses", h.ResponsesWebsocket)
			server := httptest.NewServer(router)
			defer server.Close()
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			t.Cleanup(func() {
				_ = conn.Close()
				select {
				case <-finalized:
				case <-time.After(3 * time.Second):
					t.Error("handler did not finalize during cleanup")
				}
			})
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			send := func(payload string) {
				t.Helper()
				if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(payload)); errWrite != nil {
					t.Fatal(errWrite)
				}
			}
			read := func(want string) {
				t.Helper()
				_, payload, errRead := conn.ReadMessage()
				if errRead != nil || ojson.GetBytesNoCopy(payload, "type").String() != want {
					t.Fatalf("read %s = %s, %v", want, payload, errRead)
				}
			}
			send(`{"type":"response.create","model":"drain-capture-model","input":[]}`)
			read("response.created")
			if duplex {
				read("response.completed")
				if executor.accepted != nil {
					send(`{"type":"response.create","input":"accepted-secret-sentinel"}`)
					select {
					case <-executor.accepted:
					case <-time.After(3 * time.Second):
						t.Fatal("executor did not accept follow-up")
					}
				}
				close(drain)
			} else {
				if mode == "during-drain" {
					close(drain)
				}
				if mode != "graceful" {
					send(`{"type":"response.create","input":"body-secret-sentinel"}`)
					send(`{"type":"response.steer","input":"steering-secret-sentinel"}`)
					send(`{"type":"type-secret-sentinel","credential":"credential-secret-sentinel"}`)
					// The reader handles interrupts immediately, so this reply proves
					// all preceding frames reached its queue or shutdown discard path.
					send(`{"type":"response.interrupt","response_id":"unknown"}`)
					read("error")
				}
				if mode != "during-drain" {
					close(drain)
				}
				close(finish)
				read("response.completed")
			}
			select {
			case <-finalized:
			case <-time.After(3 * time.Second):
				t.Fatal("handler did not finalize")
			}
			matches, err := filepath.Glob(filepath.Join(logsDir, "*.log"))
			if err != nil || len(matches) != 1 {
				t.Fatalf("request logs = %v, %v", matches, err)
			}
			body, err := os.ReadFile(matches[0])
			if err != nil {
				t.Fatal(err)
			}
			if mode == "graceful" {
				if !strings.Contains(filepath.Base(matches[0]), "-closed--") {
					t.Fatalf("graceful log = %s, want closed name", filepath.Base(matches[0]))
				}
				return
			}
			if strings.Contains(filepath.Base(matches[0]), "-closed--") {
				t.Errorf("discarded input published under closed name: %s", filepath.Base(matches[0]))
			}
			if duplex {
				if strings.Contains(string(body), "accepted-secret-sentinel") {
					t.Error("shutdown diagnostic leaked accepted follow-up body")
				}
				return
			}
			if got := strings.Count(string(body), "request.discarded"); got != 3 {
				t.Errorf("discard diagnostics = %d, want 3", got)
			}
			for _, secret := range []string{"body-secret-sentinel", "steering-secret-sentinel", "type-secret-sentinel", "credential-secret-sentinel"} {
				if strings.Contains(string(body), secret) {
					t.Errorf("discard diagnostic leaked %s", secret)
				}
			}
		})
	}
}

type responsesWebsocketDiscardTimeline struct {
	*websocketTimelineLog
	discarded chan struct{}
}

func (l *responsesWebsocketDiscardTimeline) Append(event string, payload []byte, timestamp time.Time) {
	l.websocketTimelineLog.Append(event, payload, timestamp)
	if event == "request.discarded" {
		l.discarded <- struct{}{}
	}
}

func TestReadResponsesWebsocketInputDrainsFullQueue(t *testing.T) {
	drain := make(chan struct{})
	ctx, cancel := context.WithCancelCause(WithResponsesWebsocketShutdown(context.Background(), drain))
	defer cancel(nil)
	timeline := &responsesWebsocketDiscardTimeline{websocketTimelineLog: newInMemoryWebsocketTimelineLog(), discarded: make(chan struct{}, 17)}
	ready := make(chan (<-chan coreexecutor.WebsocketInput), 1)
	finalized := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := responsesWebsocketUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		var epoch atomic.Uint64
		input, done := readResponsesWebsocketInput(ctx, cancel, conn, func([]byte) error { return nil }, newResponsesLocalInterrupt(), newResponsesWebsocketWriter(conn), timeline, &epoch)
		ready <- input
		<-done
		for message := range input {
			appendResponsesWebsocketDiscardDiagnostic(timeline, message.Payload)
		}
		close(finalized)
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		select {
		case <-finalized:
		case <-time.After(3 * time.Second):
			t.Error("reader did not finalize")
		}
	})
	input := <-ready
	payload := []byte(`{"type":"response.create","input":"full-queue-secret"}`)
	for range 16 {
		if errWrite := conn.WriteMessage(websocket.TextMessage, payload); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(input) != 16 {
		if time.Now().After(deadline) {
			t.Fatal("reader did not fill bounded input queue")
		}
		runtime.Gosched()
	}
	if cap(input) != 16 {
		t.Fatalf("input capacity = %d, want 16", cap(input))
	}
	close(drain)
	if errWrite := conn.WriteMessage(websocket.TextMessage, payload); errWrite != nil {
		t.Fatal(errWrite)
	}
	select {
	case <-timeline.discarded:
	case <-time.After(3 * time.Second):
		t.Fatal("full queue blocked the reader during shutdown")
	}
	_ = conn.Close()
	select {
	case <-finalized:
	case <-time.After(3 * time.Second):
		t.Fatal("reader did not finalize")
	}
	if got := strings.Count(timeline.String(), "request.discarded"); got != 17 {
		t.Errorf("discard diagnostics = %d, want 17", got)
	}
	if strings.Contains(timeline.String(), "full-queue-secret") {
		t.Error("discard diagnostic leaked queued body")
	}
}
