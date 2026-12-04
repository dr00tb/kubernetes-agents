// Package signal sends messages through the signal-cli REST API and reads
// replies from the signal-cli daemon's JSON-RPC socket.
package signal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"
)

// Client talks to one signal-cli account on behalf of one owner.
type Client struct {
	URL     string // REST API, e.g. http://signal-cli:8080
	RPCAddr string // daemon JSON-RPC socket relay, host:port
	Bot     string // the account's ACI
	Owner   string // the only sender whose messages are accepted
	HTTP    *http.Client
}

// Send sends text to the owner. Signal renders **bold**, *italic*, `monospace`
// and ~strikethrough~. It returns the message timestamp, which identifies the
// message when the owner quotes it, or 0 if the response did not include one.
func (c *Client) Send(ctx context.Context, text string) (int64, error) {
	body, _ := json.Marshal(map[string]any{
		"number": c.Bot, "recipients": []string{c.Owner}, "message": text, "text_mode": "styled",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/v2/send", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return 0, fmt.Errorf("signal send: HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(raw))
	}
	return parseTimestamp(raw), nil
}

// parseTimestamp reads the timestamp from a send response. The message is sent
// whatever this returns: an unexpected shape must not look like a failed send,
// or the caller would send it again.
func parseTimestamp(raw []byte) int64 {
	var one struct {
		Timestamp json.Number `json:"timestamp"`
	}
	if err := json.Unmarshal(raw, &one); err != nil {
		var many []struct {
			Timestamp json.Number `json:"timestamp"`
		}
		if json.Unmarshal(raw, &many) != nil || len(many) == 0 {
			slog.Warn("unexpected signal send response", "body", string(raw[:min(len(raw), 200)]))
			return 0
		}
		one.Timestamp = many[0].Timestamp
	}
	ts, _ := one.Timestamp.Int64()
	return ts
}

// Read tells the owner that their messages with those timestamps were read:
// Signal shows it on each one, if they have read receipts turned on.
func (c *Client) Read(ctx context.Context, timestamps []int64) error {
	for _, ts := range timestamps {
		body, _ := json.Marshal(map[string]any{"recipient": c.Owner, "receipt_type": "read", "timestamp": ts})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/v1/receipts/"+c.Bot, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		hc := c.HTTP
		if hc == nil {
			hc = &http.Client{Timeout: 30 * time.Second}
		}
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return fmt.Errorf("signal receipt: HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(raw))
		}
	}
	return nil
}

// Attachment is a file the owner sent with a message. signal-cli keeps it;
// Attachment fetches it.
type Attachment struct {
	ID   string `json:"id"`
	Name string `json:"name"` // as the owner's device named it; often empty for photos
	Type string `json:"type"`
	Size int64  `json:"size"`
}

// longText is how Signal carries a message too long for its text field
// (about 2000 characters): the field holds the beginning and this
// attachment the whole of it.
const longText = "text/x-signal-plain"

// Attachment opens a received attachment.
func (c *Client) Attachment(ctx context.Context, id string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/v1/attachments/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	hc := c.HTTP
	if hc == nil {
		// no overall timeout: an attachment can be large
		hc = &http.Client{}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		resp.Body.Close()
		return nil, fmt.Errorf("signal attachment: HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(raw))
	}
	return resp.Body, nil
}

// expand replaces the text of a long message with all of it.
func (c *Client) expand(ctx context.Context, m *Message) {
	var rest []Attachment
	for _, a := range m.Attachments {
		if a.Type != longText {
			rest = append(rest, a)
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		body, err := c.Attachment(ctx, a.ID)
		if err == nil {
			var raw []byte
			raw, err = io.ReadAll(io.LimitReader(body, 1<<20))
			body.Close()
			if err == nil && len(raw) > 0 {
				m.Text = string(raw)
			}
		}
		cancel()
		if err != nil {
			slog.Warn("reading the rest of a long message; using its beginning", "err", err)
		}
	}
	m.Attachments = rest
}

// Message is a message from the owner: text, attachments or both.
type Message struct {
	Text        string
	Quoted      int64 // timestamp of the message it quotes, or 0
	Timestamp   int64 // identifies the message, for Read
	Attachments []Attachment
}

// Listen calls handle for every message the owner sends, until ctx ends.
// It reconnects when the connection drops, and calls onState whenever it
// starts or stops hearing: signal-cli keeps no history, so what the owner
// sends in between is lost, and the caller may want to say so.
//
// The daemon pushes one JSON-RPC notification per line to every connected
// client. (The REST API's receive websocket does not forward them for an
// account without a phone number, so this goes to the daemon directly.)
func (c *Client) Listen(ctx context.Context, handle func(Message), onState func(connected bool)) {
	for ctx.Err() == nil {
		err := c.listenOnce(ctx, handle, onState)
		if ctx.Err() != nil {
			return
		}
		slog.Warn("signal listener disconnected; reconnecting", "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

func (c *Client) listenOnce(ctx context.Context, handle func(Message), onState func(connected bool)) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", c.RPCAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	// unblock the read when ctx ends
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	slog.Info("listening for Signal messages", "addr", c.RPCAddr)
	onState(true)
	defer onState(false)
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 32<<20)
	for sc.Scan() {
		if m, ok := c.parse(sc.Bytes()); ok {
			c.expand(ctx, &m)
			handle(m)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.EOF
}

func (c *Client) parse(line []byte) (Message, bool) {
	var frame struct {
		Method string `json:"method"`
		Params struct {
			Account  string `json:"account"`
			Envelope struct {
				SourceUUID  string `json:"sourceUuid"`
				Timestamp   int64  `json:"timestamp"`
				DataMessage struct {
					Message     string `json:"message"`
					Attachments []struct {
						ID          string `json:"id"`
						Filename    string `json:"filename"`
						ContentType string `json:"contentType"`
						Size        int64  `json:"size"`
					} `json:"attachments"`
					Quote struct {
						ID int64 `json:"id"`
					} `json:"quote"`
				} `json:"dataMessage"`
			} `json:"envelope"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &frame) != nil || frame.Method != "receive" || frame.Params.Account != c.Bot {
		return Message{}, false
	}
	env := frame.Params.Envelope
	if env.SourceUUID != c.Owner || (env.DataMessage.Message == "" && len(env.DataMessage.Attachments) == 0) {
		return Message{}, false
	}
	m := Message{Text: env.DataMessage.Message, Quoted: env.DataMessage.Quote.ID, Timestamp: env.Timestamp}
	for _, a := range env.DataMessage.Attachments {
		if a.ID != "" {
			m.Attachments = append(m.Attachments, Attachment{ID: a.ID, Name: a.Filename, Type: a.ContentType, Size: a.Size})
		}
	}
	return m, true
}
