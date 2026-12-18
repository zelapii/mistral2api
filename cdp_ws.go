package mistral2api

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type cdpMessage struct {
	ID     int             `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type CDP struct {
	ws      *websocket.Conn
	mu      sync.Mutex
	nextID  int
	timeout time.Duration
}

func DialCDP(wsURL string, timeout time.Duration) (*CDP, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 30 * time.Second}
	ws, _, err := dialer.Dial(wsURL, nil)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(256 << 20)
	return &CDP{ws: ws, timeout: timeout}, nil
}

func (c *CDP) Send(method string, params any) (json.RawMessage, error) {
	return c.SendTimeout(method, params, c.timeout)
}

func (c *CDP) SendTimeout(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	id := c.nextID
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if err := c.ws.WriteJSON(msg); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for {
		_ = c.ws.SetReadDeadline(deadline)
		var m cdpMessage
		if err := c.ws.ReadJSON(&m); err != nil {
			return nil, err
		}
		if m.ID != id {
			continue
		}
		if m.Error != nil {
			return nil, fmt.Errorf("CDP %s: %s", method, m.Error.Message)
		}
		return m.Result, nil
	}
}

type evalResult struct {
	Result struct {
		Type        string          `json:"type"`
		Value       json.RawMessage `json:"value"`
		Description string          `json:"description"`
	} `json:"result"`
	ExceptionDetails *struct {
		Text      string `json:"text"`
		Exception *struct {
			Description string `json:"description"`
		} `json:"exception"`
	} `json:"exceptionDetails"`
}

func (c *CDP) Eval(expr string, awaitPromise bool, timeout time.Duration) (any, error) {
	raw, err := c.SendTimeout("Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  awaitPromise,
	}, timeout)
	if err != nil {
		return nil, err
	}
	var res evalResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	if res.ExceptionDetails != nil {
		msg := res.ExceptionDetails.Text
		if res.ExceptionDetails.Exception != nil && res.ExceptionDetails.Exception.Description != "" {
			msg = res.ExceptionDetails.Exception.Description
		}
		return nil, fmt.Errorf("JS error: %s", msg)
	}
	if len(res.Result.Value) == 0 {
		return nil, nil
	}
	var out any
	if err := json.Unmarshal(res.Result.Value, &out); err != nil {
		return string(res.Result.Value), nil
	}
	return out, nil
}

func (c *CDP) EvalString(expr string, timeout time.Duration) (string, error) {
	v, err := c.Eval(expr, false, timeout)
	if err != nil {
		return "", err
	}
	s, _ := v.(string)
	return s, nil
}

func (c *CDP) Close() {
	if c.ws != nil {
		_ = c.ws.Close()
	}
}
