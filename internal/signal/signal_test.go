package signal

import "testing"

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
