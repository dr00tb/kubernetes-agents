package signal

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseTimestamp(t *testing.T) {
	for in, want := range map[string]int64{
		`{"timestamp":"1796158081000"}`:   1796158081000,
		`{"timestamp":1796158081000}`:     1796158081000,
		`[{"timestamp":"1796158081000"}]`: 1796158081000,
		`[]`:                              0,
		`garbage`:                         0,
	} {
		if got := parseTimestamp([]byte(in)); got != want {
			t.Errorf("%s: got %d, want %d", in, got, want)
		}
	}
}

func TestParse(t *testing.T) {
	c := &Client{Bot: "bot", Owner: "me"}
	frame := func(account, source, text string) []byte {
		return []byte(`{"jsonrpc":"2.0","method":"receive","params":{"account":"` + account + `","envelope":{"sourceUuid":"` + source + `","timestamp":77,"dataMessage":{"message":"` + text + `","quote":{"id":42}}}}}`)
	}
	m, ok := c.parse(frame("bot", "me", "yes"))
	if !ok || m.Text != "yes" || m.Quoted != 42 || m.Timestamp != 77 {
		t.Fatalf("got %+v %v", m, ok)
	}
	if _, ok := c.parse(frame("bot", "stranger", "yes")); ok {
		t.Fatal("accepted a message from someone else")
	}
	if _, ok := c.parse(frame("other", "me", "yes")); ok {
		t.Fatal("accepted a message for another account")
	}
}

func TestAttachments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/attachments/long.txt" {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, "the whole message")
	}))
	defer srv.Close()
	c := &Client{URL: srv.URL, Bot: "bot", Owner: "me"}
	m, ok := c.parse([]byte(`{"method":"receive","params":{"account":"bot","envelope":{"sourceUuid":"me","timestamp":5,"dataMessage":{"message":"the who","attachments":[{"id":"long.txt","contentType":"text/x-signal-plain","size":17},{"id":"p.jpg","contentType":"image/jpeg","filename":null,"size":900}]}}}}`))
	if !ok || len(m.Attachments) != 2 {
		t.Fatalf("got %+v %v", m, ok)
	}
	c.expand(context.Background(), &m)
	if m.Text != "the whole message" || len(m.Attachments) != 1 || m.Attachments[0] != (Attachment{ID: "p.jpg", Type: "image/jpeg", Size: 900}) {
		t.Fatalf("got %+v", m)
	}
	// a picture with no text is still a message
	if m, ok := c.parse([]byte(`{"method":"receive","params":{"account":"bot","envelope":{"sourceUuid":"me","dataMessage":{"message":null,"attachments":[{"id":"p.jpg"}]}}}}`)); !ok || len(m.Attachments) != 1 {
		t.Fatalf("got %+v %v", m, ok)
	}
}
