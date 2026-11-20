package signalcli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// RPCError is a JSON-RPC error response.
type RPCError struct {
	Method  string          `json:"-"`
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("signal-cli %s: %d %s", e.Method, e.Code, e.Message)
}

// ErrClosed is returned by calls on a client whose process has exited.
var ErrClosed = errors.New("signal-cli: process not running")

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcMessage struct {
	ID     *int64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
}

// client speaks newline-delimited JSON-RPC 2.0 over one signal-cli
// process's stdin/stdout. Responses are matched to calls by id;
// notifications (method "receive") go to notify. One client lives exactly
// as long as one process.
type client struct {
	w      io.Writer
	notify chan<- json.RawMessage

	mu      sync.Mutex // guards writes, nextID, pending, err
	nextID  int64
	pending map[int64]chan rpcMessage
	err     error // set once the read loop ends
}

func newClient(w io.Writer, notify chan<- json.RawMessage) *client {
	return &client{w: w, notify: notify, pending: map[int64]chan rpcMessage{}}
}

// Call invokes method and decodes the result into out (if non-nil).
func (c *client) Call(ctx context.Context, method string, params, out any) error {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return ErrClosed
	}
	c.nextID++
	id := c.nextID
	ch := make(chan rpcMessage, 1)
	c.pending[id] = ch
	line, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err == nil {
		_, err = c.w.Write(append(line, '\n'))
	}
	if err != nil {
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("signal-cli %s: write: %w", method, err)
	}
	c.mu.Unlock()

	select {
	case m, ok := <-ch:
		if !ok {
			return fmt.Errorf("signal-cli %s: %w", method, ErrClosed)
		}
		if m.Error != nil {
			m.Error.Method = method
			return m.Error
		}
		if out != nil && len(m.Result) > 0 && string(m.Result) != "null" {
			if err := json.Unmarshal(m.Result, out); err != nil {
				return fmt.Errorf("signal-cli %s: decode result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// readLoop reads stdout until EOF, then fails every pending call. It never
// blocks on a handler: notifications go to a buffered channel drained by
// the dispatcher, so a handler may itself call the client (a handler that
// replies) without deadlocking the response it waits for.
func (c *client) readLoop(r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 16<<20) // long texts, many attachments
	var err error
	for sc.Scan() {
		var m rpcMessage
		if jerr := json.Unmarshal(sc.Bytes(), &m); jerr != nil {
			continue // signal-cli only writes JSON to stdout; tolerate junk
		}
		switch {
		case m.ID != nil && m.Method == "":
			c.mu.Lock()
			ch, ok := c.pending[*m.ID]
			delete(c.pending, *m.ID)
			c.mu.Unlock()
			if ok {
				ch <- m
			}
		case m.Method == "receive":
			c.notify <- m.Params
		}
	}
	if err = sc.Err(); err == nil {
		err = io.EOF
	}
	c.mu.Lock()
	c.err = err
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
	return err
}
