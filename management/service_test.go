package management

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"

	"github.com/cloudflare/cloudflared/internal/test"
)

var (
	noopLogger         = zerolog.New(io.Discard)
	managementHostname = "https://management.argotunnel.com"
)

func TestDisableDiagnosticRoutes(t *testing.T) {
	mgmt := New("management.argotunnel.com", false, "1.1.1.1:80", uuid.Nil, "", &noopLogger, nil)
	for _, path := range []string{"/metrics", "/debug/pprof/goroutine", "/debug/pprof/heap"} {
		t.Run(strings.ReplaceAll(path, "/", "_"), func(t *testing.T) {
			req := httptest.NewRequest("GET", managementHostname+path+"?access_token="+validToken, nil)
			recorder := httptest.NewRecorder()
			mgmt.ServeHTTP(recorder, req)
			resp := recorder.Result()
			require.Equal(t, http.StatusNotFound, resp.StatusCode)
		})
	}
}

func TestReadEventsLoop(t *testing.T) {
	sentEvent := EventStartStreaming{
		ClientEvent: ClientEvent{Type: StartStreaming},
	}
	client, server := test.WSPipe(nil, nil)
	client.CloseRead(context.Background())
	defer func() {
		_ = client.Close(websocket.StatusInternalError, "")
	}()
	go func() {
		err := WriteEvent(client, context.Background(), &sentEvent)
		assert.NoError(t, err)
	}()
	m := ManagementService{
		log: &noopLogger,
	}
	events := make(chan *ClientEvent)
	go m.readEvents(server, context.Background(), events)
	event := <-events
	require.Equal(t, sentEvent.Type, event.Type)
	_ = server.Close(websocket.StatusInternalError, "")
}

func TestReadEventsLoop_ContextCancelled(t *testing.T) {
	client, server := test.WSPipe(nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	client.CloseRead(ctx)
	defer func() {
		_ = client.Close(websocket.StatusInternalError, "")
	}()
	m := ManagementService{
		log: &noopLogger,
	}
	events := make(chan *ClientEvent)
	go func() {
		time.Sleep(time.Second)
		cancel()
	}()
	// Want to make sure this function returns when context is cancelled
	m.readEvents(server, ctx, events)
	_ = server.Close(websocket.StatusInternalError, "")
}

func TestCanStartStream_NoSessions(t *testing.T) {
	m := ManagementService{
		log: &noopLogger,
		logger: &Logger{
			Log: &noopLogger,
		},
	}
	_, cancel := context.WithCancel(context.Background())
	session := newSession(0, actor{}, cancel)
	assert.True(t, m.canStartStream(session))
}

func TestCanStartStream_ExistingSessionDifferentActor(t *testing.T) {
	m := ManagementService{
		log: &noopLogger,
		logger: &Logger{
			Log: &noopLogger,
		},
	}
	_, cancel := context.WithCancel(context.Background())
	session1 := newSession(0, actor{ID: "test"}, cancel)
	assert.True(t, m.canStartStream(session1))
	m.logger.Listen(session1)
	assert.True(t, session1.Active())

	// Try another session
	session2 := newSession(0, actor{ID: "test2"}, cancel)
	assert.Equal(t, 1, m.logger.ActiveSessions())
	assert.False(t, m.canStartStream(session2))

	// Close session1
	m.logger.Remove(session1)
	assert.True(t, session1.Active()) // Remove doesn't stop a session
	session1.Stop()
	assert.False(t, session1.Active())
	assert.Equal(t, 0, m.logger.ActiveSessions())

	// Try session2 again
	assert.True(t, m.canStartStream(session2))
}

func TestCanStartStream_ExistingSessionSameActor(t *testing.T) {
	m := ManagementService{
		log: &noopLogger,
		logger: &Logger{
			Log: &noopLogger,
		},
	}
	actor := actor{ID: "test"}
	_, cancel := context.WithCancel(context.Background())
	session1 := newSession(0, actor, cancel)
	assert.True(t, m.canStartStream(session1))
	m.logger.Listen(session1)
	assert.True(t, session1.Active())

	// Try another session
	session2 := newSession(0, actor, cancel)
	assert.Equal(t, 1, m.logger.ActiveSessions())
	assert.True(t, m.canStartStream(session2))
	// session1 is removed and stopped
	assert.Equal(t, 0, m.logger.ActiveSessions())
	assert.False(t, session1.Active())
}

// countingContext counts how often a loop looks at the context, which is once per round for a select.
type countingContext struct {
	context.Context
	rounds atomic.Int64
}

func (c *countingContext) Done() <-chan struct{} {
	c.rounds.Add(1)
	return c.Context.Done()
}

// Validate that an idle stream waits for the next log event instead of using a full CPU core
func TestStreamLogs_WaitsWhenIdle(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &countingContext{Context: parent}
	m := ManagementService{log: &noopLogger}
	session := newSession(logWindow, actor{}, cancel)
	session.active.Store(true)

	done := make(chan struct{})
	go func() {
		defer close(done)
		m.streamLogs(nil, ctx, session)
	}()
	require.Eventually(t, func() bool { return ctx.rounds.Load() > 0 }, 5*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int64(1), ctx.rounds.Load())

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "expected the stream to end with the connection")
	}
	assert.False(t, session.Active())
}

// Validate that log events left over from before a stop aren't sent when the client starts streaming again
func TestStreamLogs_DropsWhenStopped(t *testing.T) {
	t.Parallel()
	client, server := test.WSPipe(nil, nil)
	server.CloseRead(t.Context())
	defer func() { _ = client.Close(websocket.StatusInternalError, "") }()
	m := ManagementService{log: &noopLogger}
	session := newSession(logWindow, actor{}, func() {})
	session.Insert(&Log{Message: "before"})
	ctx := &countingContext{Context: t.Context()}
	go m.streamLogs(server, ctx, session)
	// The second round starts once the first log event was dropped
	require.Eventually(t, func() bool { return ctx.rounds.Load() > 1 }, 5*time.Second, time.Millisecond)

	session.active.Store(true)
	session.Insert(&Log{Message: "after"})
	requireLog(t, client, "after")
}

// Validate that a client can stop and start streaming again on the same connection
func TestLogs_StopAndStartAgain(t *testing.T) {
	t.Parallel()
	logger, client, _ := dialLogs(t)

	// Stopping before starting leaves the session inactive
	requireStop(t, logger, client)
	for round := range 3 {
		requireStart(t, logger, client, nil)
		for i := range 5 {
			message := fmt.Sprintf("round %d log %d", round, i)
			_, err := fmt.Fprintf(logger, `{"level":"info","message":%q}`, message)
			require.NoError(t, err)
			requireLog(t, client, message)
		}
		// Stopping again leaves the session inactive too
		requireStop(t, logger, client)
		requireStop(t, logger, client)
	}
}

// Validate that log events still queued at a stop aren't sent when the client starts again before they are read
func TestLogs_DropsQueuedWhenStartedAgain(t *testing.T) {
	t.Parallel()
	logger, client, _ := dialLogs(t)
	const large = 8 << 20
	client.SetReadLimit(2 * large)
	requireStart(t, logger, client, nil)
	logger.mu.RLock()
	require.Len(t, logger.sessions, 1)
	session := logger.sessions[0]
	logger.mu.RUnlock()

	// This one is larger than the socket buffers, so the next one stays queued until the client reads the rest of it
	session.Insert(&Log{Level: Info, Message: strings.Repeat("a", large)})
	_, reader, err := client.Reader(t.Context())
	require.NoError(t, err)
	session.Insert(&Log{Level: Info, Message: "before"})

	requireStop(t, logger, client)
	level := Error
	requireStart(t, logger, client, &StreamingFilters{Level: &level})
	session.Insert(&Log{Level: Error, Message: "after"})
	_, err = io.Copy(io.Discard, reader)
	require.NoError(t, err)
	requireLog(t, client, "after")
}

// Validate that nothing is left running when the client closes the connection while there are no log events to send
func TestLogs_EndsWhenClientCloses(t *testing.T) {
	t.Parallel()
	logger, client, done := dialLogs(t)
	requireStart(t, logger, client, nil)

	require.NoError(t, client.Close(websocket.StatusNormalClosure, ""))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "expected the request to end with the connection")
	}
	assert.Equal(t, 0, logger.ActiveSessions())
}

// dialLogs connects a client to the logs endpoint. The returned channel is closed when the request ends. The context of
// a hijacked request isn't cancelled by net/http when the client closes the connection.
func dialLogs(t *testing.T) (*Logger, *websocket.Conn, <-chan struct{}) {
	t.Helper()
	logger := &Logger{Log: &noopLogger}
	mgmt := New("management.argotunnel.com", false, "1.1.1.1:80", uuid.Nil, "", &noopLogger, logger)
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		mgmt.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if tcpConn, ok := conn.(*net.TCPConn); ok {
				// Keeps the system from growing the buffer, so that a client that doesn't read holds up the server
				_ = tcpConn.SetReadBuffer(64 << 10)
			}
			return conn, err
		},
	}
	client, _, err := websocket.Dial(t.Context(), server.URL+"/logs?access_token="+validToken, &websocket.DialOptions{ // nolint: bodyclose // Dial documents that the body never needs to be closed
		HTTPClient: &http.Client{Transport: transport},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close(websocket.StatusNormalClosure, "") })
	return logger, client, done
}

// requireStart starts streaming and waits until the session is active
func requireStart(t *testing.T, logger *Logger, client *websocket.Conn, filters *StreamingFilters) {
	t.Helper()
	start := &EventStartStreaming{ClientEvent: ClientEvent{Type: StartStreaming}, Filters: filters}
	require.NoError(t, WriteEvent(client, t.Context(), start))
	require.Eventually(t, func() bool { return logger.ActiveSessions() == 1 }, 5*time.Second, time.Millisecond)
}

// requireStop stops streaming and waits until the session is inactive
func requireStop(t *testing.T, logger *Logger, client *websocket.Conn) {
	t.Helper()
	require.NoError(t, WriteEvent(client, t.Context(), &EventStopStreaming{ClientEvent: ClientEvent{Type: StopStreaming}}))
	require.Eventually(t, func() bool { return logger.ActiveSessions() == 0 }, 5*time.Second, time.Millisecond)
}

// requireLog reads the next event and expects it to be a single log with the message
func requireLog(t *testing.T, client *websocket.Conn, message string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	event, err := ReadServerEvent(client, ctx)
	require.NoError(t, err)
	logs, ok := IntoServerEvent[EventLog](event, Logs)
	require.True(t, ok)
	require.Len(t, logs.Logs, 1)
	require.Equal(t, message, logs.Logs[0].Message)
}
