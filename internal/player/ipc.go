// SPDX-License-Identifier: MPL-2.0
package player

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"time"
)

// ipc.go — the mpv JSON IPC client (design §3.3).
//
// Transport: a Unix socket, newline-delimited JSON. Requests
// carry request_id; responses are {"request_id": N, "error":
// "success"|"<reason>", "data": ...}; events have no request_id
// and carry {"event": ...}. One goroutine reads lines and
// dispatches by request_id, everything else goes to the event
// callback. Every command has a 5-second timeout.

// ipcCommandTimeout bounds one IPC round-trip.
const ipcCommandTimeout = 5 * time.Second

type ipcResult struct {
	data any
	err  string
}

// ipcClient is one connected mpv IPC socket.
type ipcClient struct {
	conn net.Conn

	sendMu  sync.Mutex // serializes Command writes
	mu      sync.Mutex
	nextID  int
	pending map[int]chan ipcResult

	onEvent func(ev map[string]any)

	closeOnce sync.Once
	closed    chan struct{}
}

// dialIPC connects to a listening mpv IPC socket.
func dialIPC(sockPath string, onEvent func(ev map[string]any)) (*ipcClient, error) {
	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		return nil, err
	}
	c := &ipcClient{
		conn:    conn,
		pending: map[int]chan ipcResult{},
		onEvent: onEvent,
		closed:  make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// Command sends one mpv command (the "command" array, e.g.
// ["seek", 12.5, "absolute"]) and returns the response data.
// The error is a plain sentence when mpv reports one, or a
// timeout after ipcCommandTimeout.
func (c *ipcClient) Command(args []any) (any, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan ipcResult, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	req, err := json.Marshal(map[string]any{"command": args, "request_id": id})
	if err != nil {
		c.dropPending(id)
		return nil, err
	}
	c.sendMu.Lock()
	_, werr := c.conn.Write(append(req, '\n'))
	c.sendMu.Unlock()
	if werr != nil {
		c.dropPending(id)
		return nil, fmt.Errorf("mpv IPC 写入失败：%v", werr)
	}

	timer := time.NewTimer(ipcCommandTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		if res.err != "" && res.err != "success" {
			return nil, fmt.Errorf("mpv：%s", res.err)
		}
		return res.data, nil
	case <-timer.C:
		c.dropPending(id)
		return nil, fmt.Errorf("mpv 命令超时（%v）：%v", ipcCommandTimeout, args[0])
	case <-c.closed:
		return nil, fmt.Errorf("mpv 已退出")
	}
}

// GetProperty is ["get_property", name].
func (c *ipcClient) GetProperty(name string) (any, error) {
	return c.Command([]any{"get_property", name})
}

// SetProperty is ["set_property", name, value].
func (c *ipcClient) SetProperty(name string, value any) error {
	_, err := c.Command([]any{"set_property", name, value})
	return err
}

// Observe is ["observe_property", id, name]: property changes
// arrive as {"event": "property-change", "id": id, ...} events.
func (c *ipcClient) Observe(id int, name string) error {
	_, err := c.Command([]any{"observe_property", id, name})
	return err
}

// Close closes the socket; pending commands fail, the read loop
// ends. Idempotent.
func (c *ipcClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.closed)
		err = c.conn.Close()
		c.mu.Lock()
		for id, ch := range c.pending {
			delete(c.pending, id)
			select {
			case ch <- ipcResult{err: "connection closed"}:
			default:
			}
		}
		c.mu.Unlock()
	})
	return err
}

func (c *ipcClient) dropPending(id int) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// readLoop reads one JSON value per line and dispatches it.
func (c *ipcClient) readLoop() {
	r := bufio.NewReader(c.conn)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			// Socket closed (mpv exited, or we closed it):
			// fail pending commands and stop. The service's
			// process monitor owns the "session ended" cleanup.
			c.Close()
			return
		}
		if len(line) == 0 {
			continue
		}
		var msg map[string]any
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if ev, ok := msg["event"].(string); ok && ev != "" {
			if c.onEvent != nil {
				c.onEvent(msg)
			}
			continue
		}
		idf, ok := msg["request_id"].(float64)
		if !ok {
			continue
		}
		id := int(idf)
		errStr, _ := msg["error"].(string)
		c.mu.Lock()
		ch, ok := c.pending[id]
		if ok {
			delete(c.pending, id)
		}
		c.mu.Unlock()
		if !ok {
			continue
		}
		select {
		case ch <- ipcResult{data: msg["data"], err: errStr}:
		default:
		}
	}
}
