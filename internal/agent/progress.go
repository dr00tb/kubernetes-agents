package agent

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dr00tb/kubernetes-agents/internal/llm"
)

// progress is what a turn has done so far, reported to the server while the
// turn runs: the owner can see that an agent is moving, and what it costs,
// before it says anything.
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
	changed bool
}

func newProgress() *progress { return &progress{at: time.Now()} }

// text notes the latest non-empty words from the agent.
func (p *progress) text(s string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Said = truncate(strings.Join(strings.Fields(s), " "), 200)
	p.at = time.Now()
	p.changed = true
}

// usage adds the tokens of one model request.
func (p *progress) usage(u llm.Usage) {
	used := u.InputTokens + u.OutputTokens
	if used == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Tokens += used
	p.Written += u.OutputTokens
	p.at = time.Now()
	p.changed = true
}

// step records one tool call, including whether it repeats the previous call.
func (p *progress) step(name string, input json.RawMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Steps++
	p.Last = describe(name, input)
	if sig := name + string(input); sig == p.prev {
		p.Repeats++
	} else {
		p.prev, p.Repeats = sig, 1
	}
	p.at = time.Now()
	p.changed = true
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

// reportProgress sends the current progress if it changed, or always if force.
func (e *Env) reportProgress(p *progress, force bool) {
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

// startProgressReports reports while a turn runs: whenever something happened,
// and every minute even when nothing did. The returned func stops it.
func (e *Env) startProgressReports(p *progress) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for n := 1; ; n++ {
			select {
			case <-stop:
				return
			case <-tick.C:
				// every fourth even when nothing happened: silence is news too
				e.reportProgress(p, n%4 == 0)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}
