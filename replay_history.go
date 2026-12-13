package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"

	"golang.org/x/net/websocket"
)

// replayHistory is private to a single connection. Disk holds the transcript;
// RAM holds exchange offsets and small bootstrap records, never a second full
// copy of a long session. A page boundary never splits consecutive user blocks.
type replayHistory struct {
	mu        sync.Mutex
	file      *os.File
	size      int64
	starts    []int64
	user      bool
	before    int
	ready     bool
	bootstrap map[string][]byte
	order     []string
}

func newReplayHistory() (*replayHistory, error) {
	f, err := os.CreateTemp("", "acp-mobile-history-*")
	if err != nil {
		return nil, err
	}
	// Unlink immediately where supported: even a crash cannot leave transcripts.
	// Windows removes the file at close instead.
	_ = os.Remove(f.Name())
	return &replayHistory{file: f, bootstrap: map[string][]byte{}}, nil
}
func (h *replayHistory) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.file.Close()
	_ = os.Remove(h.file.Name())
}

func (h *replayHistory) append(line []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	var m struct {
		Method string                     `json:"method"`
		Result map[string]json.RawMessage `json:"result"`
		Params struct {
			Update struct {
				Kind string `json:"sessionUpdate"`
			} `json:"update"`
		} `json:"params"`
	}
	if err := json.Unmarshal(line, &m); err != nil {
		return err
	}
	user := m.Method == "session/update" && m.Params.Update.Kind == "user_message_chunk"
	if user && !h.user {
		h.starts = append(h.starts, h.size)
	}
	// Settings can arrive between the text and image blocks of one prompt.
	metadata := m.Method == "acp-multiplex/meta"
	switch m.Params.Update.Kind {
	case "available_commands_update", "current_mode_update", "config_option_update", "usage_update", "session_info_update":
		metadata = true
	}
	if !metadata {
		h.user = user
	}
	key := ""
	if m.Method == "acp-multiplex/meta" {
		key = "meta"
	}
	if m.Result["agentInfo"] != nil {
		key = "initialize"
	}
	if m.Result["sessionId"] != nil {
		key = "session"
	}
	switch m.Params.Update.Kind {
	case "current_mode_update", "available_commands_update", "config_option_update":
		key = m.Params.Update.Kind
	}
	if key != "" {
		if _, ok := h.bootstrap[key]; !ok {
			h.order = append(h.order, key)
		}
		h.bootstrap[key] = append([]byte(nil), line...)
	}
	n, err := h.file.Write(append(append([]byte(nil), line...), '\n'))
	h.size += int64(n)
	return err
}

func historyFrame(ws *websocket.Conn, method string, params any) error {
	return websocket.JSON.Send(ws, struct {
		Method string `json:"method"`
		Params any    `json:"params"`
	}{method, params})
}

// sendPage is serialized with initial capture and other page requests. Live
// frames may interleave: the browser keeps history records in a separate buffer.
func (h *replayHistory) sendPage(ws *websocket.Conn, initial bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if initial {
		h.before = len(h.starts)
		for _, key := range h.order {
			if err := websocket.Message.Send(ws, string(h.bootstrap[key])); err != nil {
				return err
			}
		}
	} else if !h.ready {
		return historyFrame(ws, "acp-mobile/history_end", map[string]any{"error": "History is still syncing", "more": true})
	}
	end := h.size
	if !initial && h.before < len(h.starts) {
		end = h.starts[h.before]
	}
	first := h.before - 4
	if first < 0 {
		first = 0
	}
	start := int64(0)
	if first > 0 {
		start = h.starts[first]
	}
	// No prompts still has a single initial page; subsequent requests are empty.
	if !initial && h.before == 0 {
		start = end
	}
	reader := bufio.NewReader(io.NewSectionReader(h.file, start, end-start))
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if initial {
				err = websocket.Message.Send(ws, string(line[:len(line)-1]))
			} else {
				err = historyFrame(ws, "acp-mobile/history_record", map[string]any{"message": json.RawMessage(line)})
			}
			if err != nil {
				return err
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("history read: %w", err)
		}
	}
	h.before = first
	h.ready = true
	method := "acp-mobile/history_end"
	if initial {
		method = "acp-mobile/history_state"
	}
	return historyFrame(ws, method, map[string]any{"more": first > 0})
}
