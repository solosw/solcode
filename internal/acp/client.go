package acp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

// Client is a JSON-RPC ACP client for a bidirectional transport.
type Client struct {
	conn           *Conn
	rw             io.ReadWriteCloser
	onNotification func(method string, params json.RawMessage)
	done           chan struct{}
	errMu          sync.Mutex
	err            error
}

func NewClient(rw io.ReadWriteCloser, onNotification func(string, json.RawMessage)) *Client {
	c := &Client{conn: NewConn(rw, rw), rw: rw, onNotification: onNotification, done: make(chan struct{})}
	go c.readLoop()
	return c
}

func (c *Client) readLoop() {
	defer close(c.done)
	for {
		msg, err := c.conn.Read()
		if err != nil {
			c.errMu.Lock()
			c.err = err
			c.errMu.Unlock()
			c.conn.Close()
			return
		}
		if isResponse(msg) || c.onNotification == nil || msg.Method == "" {
			continue
		}
		c.onNotification(msg.Method, append(json.RawMessage(nil), msg.Params...))
	}
}

func (c *Client) Call(ctx context.Context, method string, params any, result any) error {
	return c.conn.Call(ctx, method, params, result)
}

func (c *Client) Notify(method string, params any) error { return c.conn.Notify(method, params) }

func (c *Client) Close() error {
	c.conn.Close()
	return c.rw.Close()
}

func (c *Client) Wait() error {
	<-c.done
	c.errMu.Lock()
	defer c.errMu.Unlock()
	if errors.Is(c.err, io.EOF) {
		return nil
	}
	return c.err
}
