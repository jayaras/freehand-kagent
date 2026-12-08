package freehand

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// maxFrame matches FreeHand's 16 MiB ACP frame limit, plus room for the newline.
const maxFrame = 16<<20 + 1

// message is one ACP JSON-RPC frame. Responses carry ID and Result or Error. Notifications carry Method.
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("ACP error %d: %s", e.Code, e.Message) }

// conn is the client side of one `freehand acp` process. A reader goroutine queues every frame in
// arrival order without bounds, because FreeHand disconnects a client that stops reading. Callers
// consume the queue in order, so a session/load response arrives after the history it replays.
type conn struct {
	w      io.Writer
	nextID int64

	mu     sync.Mutex
	queue  []message
	err    error
	signal chan struct{}
}

func newConn(r io.Reader, w io.Writer) *conn {
	c := &conn{w: w, signal: make(chan struct{}, 1)}
	go c.read(r)
	return c
}

func (c *conn) read(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), maxFrame)
	for scanner.Scan() {
		var msg message
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			c.fail(fmt.Errorf("decode ACP frame: %w", err))
			return
		}
		c.mu.Lock()
		c.queue = append(c.queue, msg)
		c.mu.Unlock()
		c.wake()
	}
	err := scanner.Err()
	if err == nil {
		err = io.EOF
	}
	c.fail(fmt.Errorf("FreeHand ACP stream closed: %w", err))
}

func (c *conn) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.mu.Unlock()
	c.wake()
}

func (c *conn) wake() {
	select {
	case c.signal <- struct{}{}:
	default:
	}
}

// next returns the next queued frame. Frames already queued are delivered before a stream error,
// but not before cancellation, because a turn can queue events faster than the sink persists them.
func (c *conn) next(ctx context.Context) (message, error) {
	for {
		if err := ctx.Err(); err != nil {
			return message{}, err
		}
		c.mu.Lock()
		if len(c.queue) > 0 {
			msg := c.queue[0]
			c.queue = c.queue[1:]
			c.mu.Unlock()
			return msg, nil
		}
		err := c.err
		c.mu.Unlock()
		if err != nil {
			return message{}, err
		}
		select {
		case <-c.signal:
		case <-ctx.Done():
			return message{}, ctx.Err()
		}
	}
}

func (c *conn) send(id *int64, method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	frame, err := json.Marshal(message{JSONRPC: "2.0", ID: id, Method: method, Params: raw})
	if err != nil {
		return err
	}
	_, err = c.w.Write(append(frame, '\n'))
	return err
}

// request sends a request and returns its ID. The caller reads the response from next.
func (c *conn) request(method string, params any) (int64, error) {
	c.nextID++
	id := c.nextID
	return id, c.send(&id, method, params)
}

func (c *conn) notify(method string, params any) error { return c.send(nil, method, params) }

// call sends a request and waits for its response, discarding frames queued before it.
func (c *conn) call(ctx context.Context, method string, params, result any) error {
	id, err := c.request(method, params)
	if err != nil {
		return err
	}
	for {
		msg, err := c.next(ctx)
		if err != nil {
			return err
		}
		if msg.ID == nil || *msg.ID != id || msg.Method != "" {
			continue
		}
		if msg.Error != nil {
			return msg.Error
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(msg.Result, result)
	}
}
