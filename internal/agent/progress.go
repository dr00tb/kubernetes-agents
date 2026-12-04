package agent

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// progress is what a turn has done so far, read from Claude Code's event
// stream and reported to the server while the turn runs: the owner can see
// that an agent is moving, and what it costs, before it says anything.
type progress struct {
	Steps   int    `json:"steps"`   // tool calls
	Last    string `json:"last"`    // the latest one, in a few words
	Said    string `json:"said"`    // the agent's latest words to itself
	Tokens  int64  `json:"tokens"`  // read and written, over all its requests
	Written int64  `json:"written"` // of which written
	Repeats int    `json:"repeats"` // how often in a row it has made the same call
	Idle    int    `json:"idle"`    // seconds since the latest event

	mu      sync.Mutex
	at      time.Time
	prev    string
	seen    map[string]bool
	final   string
	changed bool
}

type event struct {
	Type    string `json:"type"`
	Result  string `json:"result"`
	Message struct {
		ID      string `json:"id"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		Usage struct {
			In     int64 `json:"input_tokens"`
			Create int64 `json:"cache_creation_input_tokens"`
			Read   int64 `json:"cache_read_input_tokens"`
			Out    int64 `json:"output_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// add takes one line of the stream.
func (p *progress) add(line []byte) {
	var ev event
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.at = time.Now()
	switch ev.Type {
	case "result":
		p.final = ev.Result
	case "assistant":
		// one message arrives as a line per part, each repeating its usage
		if id := ev.Message.ID; id != "" && !p.seen[id] {
			if p.seen == nil {
				p.seen = map[string]bool{}
			}
			p.seen[id] = true
			u := ev.Message.Usage
			p.Tokens += u.In + u.Create + u.Read + u.Out
			p.Written += u.Out
		}
		for _, c := range ev.Message.Content {
			switch c.Type {
			case "text":
				if s := strings.TrimSpace(c.Text); s != "" {
					p.Said = truncate(strings.Join(strings.Fields(s), " "), 200)
				}
			case "tool_use":
				p.Steps++
				p.Last = describe(c.Name, c.Input)
				if sig := c.Name + string(c.Input); sig == p.prev {
					p.Repeats++
				} else {
					p.prev, p.Repeats = sig, 1
				}
			}
		}
		p.changed = true
	}
}

// describe says what a tool call is in a few words.
func describe(name string, input json.RawMessage) string {
	var in struct {
		Description string `json:"description"`
		Command     string `json:"command"`
		FilePath    string `json:"file_path"`
		URL         string `json:"url"`
		Query       string `json:"query"`
		Pattern     string `json:"pattern"`
	}
	_ = json.Unmarshal(input, &in)
	if i := strings.LastIndex(name, "__"); i >= 0 {
		name = name[i+2:]
	}
	detail := in.Description
	for _, s := range []string{in.Command, in.URL, in.Query, in.Pattern} {
		if detail == "" {
			detail = s
		}
	}
	if detail == "" && in.FilePath != "" {
		detail = filepath.Base(in.FilePath)
	}
	if detail == "" {
		return name
	}
	return name + ": " + truncate(strings.Join(strings.Fields(detail), " "), 90)
}

// follow reads the stream to its end, copying it to log, and reports to the
// server about once a minute, sooner after something happened. It returns
// the agent's final words.
func (e *Env) follow(stream io.Reader, log io.Writer) string {
	p := &progress{at: time.Now()}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	report := func(force bool) {
		p.mu.Lock()
		send := force || p.changed
		p.changed = false
		p.Idle = int(time.Since(p.at).Seconds())
		body, _ := json.Marshal(p)
		p.mu.Unlock()
		if send {
			_ = e.call(http.MethodPost, "progress", json.RawMessage(body), nil)
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for n := 1; ; n++ {
			select {
			case <-stop:
				return
			case <-tick.C:
				// every fourth even when nothing happened: silence is news too
				report(n%4 == 0)
			}
		}
	}()
	r := bufio.NewReaderSize(stream, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if log != nil {
				_, _ = log.Write(line)
			}
			p.add(line)
		}
		if err != nil {
			break
		}
	}
	close(stop)
	wg.Wait()
	report(true)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.final != "" {
		return p.final
	}
	return p.Said
}
