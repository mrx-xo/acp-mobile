package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// Grouping responses ahead of notifications moves records across the explicit
// replay boundary. The browser must see the exact order the proxy sent.
func TestReplayBridgePreservesBoundariesAndRecordOrder(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "acp-replay-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "peer.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	frames := []string{
		`{"jsonrpc":"2.0","method":"acp-multiplex/replay_start"}`,
		`{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","text":"history"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"fs/read_text_file","params":{"path":"/nonexistent/replay-fixture"}}`,
		`{"jsonrpc":"2.0","id":0,"result":{"sessionId":"test"}}`,
		`{"jsonrpc":"2.0","method":"acp-multiplex/replay_complete"}`,
		`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`,
	}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		payload := strings.Join(frames, "\n") + "\n"
		// Split inside the start marker to exercise NDJSON framing too.
		io.WriteString(conn, payload[:17])
		io.WriteString(conn, payload[17:])
		io.Copy(io.Discard, conn)
	}()
	srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		bridgeWebSocket(ws, path)
	}))
	t.Cleanup(srv.Close)
	ws, err := websocket.Dial(strings.Replace(srv.URL, "http:", "ws:", 1), "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i, want := range frames {
		var got string
		if err := websocket.Message.Receive(ws, &got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("frame %d = %s, want %s", i, got, want)
		}
	}
}

// Unlike the legacy order test, this exercises the opt-in paging contract and
// ensures a history request cannot reach the agent as an unknown RPC.
func TestRecentReplayPagesWithoutForwardingHistoryRequests(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "acp-pages-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "peer.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	forwarded := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		fmt.Fprintln(c, `{"method":"acp-multiplex/replay_start"}`)
		fmt.Fprintln(c, `{"id":0,"result":{"sessionId":"paged","modes":{"currentModeId":"ask"}}}`)
		for i := 0; i < 10; i++ {
			fmt.Fprintf(c, `{"method":"session/update","params":{"sessionId":"paged","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"question-%d"}}}}`+"\n", i)
			fmt.Fprintf(c, `{"method":"session/update","params":{"sessionId":"paged","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"answer-%d"}}}}`+"\n", i)
			fmt.Fprintln(c, `{"method":"session/update","params":{"update":{"sessionUpdate":"turn_complete"}}}`)
		}
		fmt.Fprintln(c, `{"method":"acp-multiplex/replay_complete"}`)
		scanner := bufio.NewScanner(c)
		if scanner.Scan() {
			forwarded <- scanner.Text()
		}
	}()
	srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) { bridgeWebSocket(ws, path) }))
	defer srv.Close()
	ws, err := websocket.Dial(wsURL(srv.URL, "/ws?history=recent"), "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	readUntil := func(end string) string {
		t.Helper()
		var all strings.Builder
		for {
			var s string
			if err := websocket.Message.Receive(ws, &s); err != nil {
				t.Fatal(err)
			}
			all.WriteString(s)
			if strings.Contains(s, `"method":"`+end+`"`) {
				return all.String()
			}
		}
	}
	initial := readUntil("acp-multiplex/replay_complete")
	if strings.Contains(initial, "question-5") || !strings.Contains(initial, "question-6") || !strings.Contains(initial, "answer-9") || !strings.Contains(initial, `"sessionId":"paged"`) || !strings.Contains(initial, `"more":true`) {
		t.Fatalf("incorrect recent window: %s", initial)
	}
	for _, want := range []struct{ first, last, absent, more string }{{"question-2", "answer-5", "question-6", `"more":true`}, {"question-0", "answer-1", "question-2", `"more":false`}} {
		websocket.Message.Send(ws, `{"method":"acp-mobile/history"}`)
		page := readUntil("acp-mobile/history_end")
		if !strings.Contains(page, want.first) || !strings.Contains(page, want.last) || strings.Contains(page, want.absent) || !strings.Contains(page, want.more) {
			t.Fatalf("incorrect older page: %s", page)
		}
	}
	websocket.Message.Send(ws, `{"method":"test/live"}`)
	select {
	case s := <-forwarded:
		if s != `{"method":"test/live"}` {
			t.Fatalf("forwarded internal request: %s", s)
		}
	case <-time.After(time.Second):
		t.Fatal("live request not forwarded")
	}
}

// Paging must keep multi-block prompts whole, retain settings from before the
// recent window, and handle sessions without user messages. The bridge test
// covers transport; these subcases isolate the exchange selection boundary.
func TestReplayHistoryExchangeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prompts int
	}{{"empty", 0}, {"single", 1}, {"paged", 6}} {
		t.Run(tc.name, func(t *testing.T) {
			h, err := newReplayHistory()
			if err != nil {
				t.Fatal(err)
			}
			defer h.close()
			add := func(s string) {
				t.Helper()
				if err := h.append([]byte(s)); err != nil {
					t.Fatal(err)
				}
			}
			add(`{"id":0,"result":{"sessionId":"identity"}}`)
			add(`{"method":"session/update","params":{"update":{"sessionUpdate":"current_mode_update","currentModeId":"ask"}}}`)
			for i := 0; i < tc.prompts; i++ {
				add(fmt.Sprintf(`{"method":"session/update","params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"prompt-%d"}}}}`, i))
				add(`{"method":"session/update","params":{"update":{"sessionUpdate":"available_commands_update","availableCommands":[]}}}`)
				add(fmt.Sprintf(`{"method":"session/update","params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"image","data":"image-%d","mimeType":"image/png"}}}}`, i))
				add(`{"method":"session/update","params":{"update":{"sessionUpdate":"turn_complete"}}}`)
			}
			srv := openHub(t, func(ws *websocket.Conn) {
				if err := h.sendPage(ws, true); err != nil {
					t.Error(err)
				}
			})
			ws, err := websocket.Dial(wsURL(srv.URL, "/ws"), "", srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			var got strings.Builder
			for {
				var s string
				if err := websocket.Message.Receive(ws, &s); err != nil {
					t.Fatal(err)
				}
				got.WriteString(s)
				if strings.Contains(s, "acp-mobile/history_state") {
					break
				}
			}
			text := got.String()
			if !strings.Contains(text, `"currentModeId":"ask"`) || !strings.Contains(text, `"sessionId":"identity"`) {
				t.Fatalf("missing bootstrap: %s", text)
			}
			if tc.prompts == 6 && (!strings.Contains(text, "prompt-2") || !strings.Contains(text, "image-2") || strings.Contains(text, "prompt-1") || strings.Contains(text, "image-1")) {
				t.Fatalf("split boundary: %s", text)
			}
		})
	}
}

func TestHistoryBackpressureDoesNotBlockCancel(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "acp-cancel-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "peer.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	forwarded := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		fmt.Fprintln(c, `{"method":"acp-multiplex/replay_start"}`)
		for i := 0; i < 5; i++ {
			fmt.Fprintf(c, `{"method":"session/update","params":{"update":{"sessionUpdate":"user_message_chunk","text":"prompt-%d"}}}`+"\n", i)
			text := "reply"
			if i == 0 {
				text = strings.Repeat("x", 16*1024*1024)
			}
			fmt.Fprintf(c, `{"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","text":"%s"}}}`+"\n", text)
		}
		fmt.Fprintln(c, `{"method":"acp-multiplex/replay_complete"}`)
		scanner := bufio.NewScanner(c)
		if scanner.Scan() {
			forwarded <- scanner.Text()
		}
	}()
	srv := openHub(t, func(ws *websocket.Conn) { bridgeWebSocket(ws, path) })
	ws, err := websocket.Dial(wsURL(srv.URL, "/ws?history=recent"), "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var s string
		if err := websocket.Message.Receive(ws, &s); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(s, "replay_complete") {
			break
		}
	}
	websocket.Message.Send(ws, `{"method":"acp-mobile/history"}`)
	// Stop reading the page: the server's download path fills its socket buffer.
	websocket.Message.Send(ws, `{"method":"session/cancel","params":{"sessionId":"live"}}`)
	select {
	case s := <-forwarded:
		if !strings.Contains(s, "session/cancel") {
			t.Fatalf("unexpected agent request: %s", s)
		}
	case <-time.After(time.Second):
		t.Fatal("history download blocked cancellation")
	}
}
