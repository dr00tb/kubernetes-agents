// Package harness runs agent tasks on AX: it queues them, starts and resumes
// their sandboxes within limits, relays their messages to the owner on Signal,
// routes the owner's replies back, and carries out what the owner approves.
package harness

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dr00tb/axh/internal/axapi"
	"github.com/dr00tb/axh/internal/config"
	"github.com/dr00tb/axh/internal/github"
	"github.com/dr00tb/axh/internal/kube"
	"github.com/dr00tb/axh/internal/signal"
	"github.com/dr00tb/axh/internal/store"
)

// Task states.
const (
	Pending  = "pending"  // waiting for a free sandbox slot
	Running  = "running"  // the agent is working on a turn
	Awaiting = "awaiting" // suspended, waiting for the owner's reply
	Resuming = "resuming" // a reply arrived; the worker will resume the task
	Done     = "done"     // finished; kept suspended until deleted
)

func active(state string) bool { return state != Done }

// Task is the harness's record of one AX task.
type Task struct {
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	Title     string    `json:"title"`
	Goal      string    `json:"goal"`
	Source    string    `json:"source,omitempty"` // dedup key, e.g. an alert fingerprint
	Repo      string    `json:"repo,omitempty"`   // owner/name the task's pull requests go to
	Token     string    `json:"token"`
	State     string    `json:"state"`
	Workspace string    `json:"workspace,omitempty"`
	Created   time.Time `json:"created"`
	Updated   time.Time `json:"updated"`

	Inbox    []string     `json:"inbox"`
	Sent     []int64      `json:"sent"`
	Messages []string     `json:"messages,omitempty"` // the last few, for /status
	Asked    bool         `json:"asked"`
	Proposal *kube.Action `json:"proposal,omitempty"`
	PRCalls  int          `json:"prCalls,omitempty"`
	PR       string       `json:"pr,omitempty"`
	TurnSent bool         `json:"turnSent,omitempty"` // a message was sent since the turn started
	Failures int          `json:"failures,omitempty"` // consecutive failed starts or resumes

	WantSuspend  bool `json:"wantSuspend,omitempty"`
	WantDelete   bool `json:"wantDelete,omitempty"`
	NeverStarted bool `json:"neverStarted,omitempty"`
}

// Messenger delivers messages to the owner.
type Messenger interface {
	Send(ctx context.Context, text string) (int64, error)
}

// Actor carries out approved actions.
type Actor interface {
	Run(ctx context.Context, a kube.Action) (string, error)
}

// Repo opens pull requests.
type Repo interface {
	Enabled() bool
	MainTarball(ctx context.Context, repo string) (string, io.ReadCloser, error)
	Open(ctx context.Context, repo string, pr *github.PullRequest, branch, footer string) (string, error)
}

// Harness is safe for concurrent use.
type Harness struct {
	cfg     *config.Config
	ax      axapi.Sandbox
	store   *store.Store
	msg     Messenger
	actor   Actor
	repo    Repo
	kinds   map[string]*Kind
	now     func() time.Time
	maxPRs  int
	approve *regexp.Regexp

	mu           sync.Mutex
	tasks        map[string]*Task
	handled      map[string]time.Time // source -> when a task was last started for it
	created      []time.Time          // task starts in the last hour
	rateNotified time.Time
	workspaces   map[string]string // kind -> ready workspace name
	lastCleanup  time.Time
	suspendedAt  map[string]time.Time // running tasks AX reports suspended, since when
}

// New loads the stored state.
func New(cfg *config.Config, sb axapi.Sandbox, st *store.Store, msg Messenger, actor Actor, repo Repo, kinds map[string]*Kind) (*Harness, error) {
	h := &Harness{
		cfg: cfg, ax: sb, store: st, msg: msg, actor: actor, repo: repo, kinds: kinds,
		now:         time.Now,
		maxPRs:      5,
		approve:     regexp.MustCompile(`(?i)^\s*(yes|y|ok|okay|approve|approved|go|go ahead|do it|sure|👍)\b`),
		tasks:       map[string]*Task{},
		handled:     map[string]time.Time{},
		workspaces:  map[string]string{},
		suspendedAt: map[string]time.Time{},
	}
	err := st.Tasks(func(data []byte) error {
		t := &Task{}
		if err := json.Unmarshal(data, t); err != nil {
			return err
		}
		h.tasks[t.Name] = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := st.Get("handled", &h.handled); err != nil {
		return nil, err
	}
	if err := st.Get("created", &h.created); err != nil {
		return nil, err
	}
	return h, nil
}

// save persists t. Called with h.mu held.
func (h *Harness) save(t *Task) {
	t.Updated = h.now()
	if err := h.store.PutTask(t.Name, t); err != nil {
		slog.Error("saving task", "task", t.Name, "err", err)
	}
}

func (h *Harness) saveMeta() {
	for k, v := range map[string]any{"handled": h.handled, "created": h.created} {
		if err := h.store.Put(k, v); err != nil {
			slog.Error("saving state", "key", k, "err", err)
		}
	}
}

// ------------------------------------------------------------------ submit

// NewTask describes a task to start.
type NewTask struct {
	Kind   string
	Title  string // header of every message the task sends
	Goal   string // the agent's first prompt
	Source string // optional: one task per source at a time, see Config.Reinvestigate
	Name   string // optional; generated from Title when empty
	Repo   string // optional; the kind's first repository when empty
}

// ErrSkipped means the task was not created on purpose: one is already active
// for the source, it was investigated recently, or the hourly limit is reached.
var ErrSkipped = errors.New("skipped")

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string, n int) string {
	s = strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > n {
		s = strings.TrimRight(s[:n], "-")
	}
	return s
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// repoFor picks the repository a task of kind k works on: the requested one if
// the kind allows it, else the kind's first, else the configured default.
func (h *Harness) repoFor(k *Kind, requested string) (string, error) {
	if len(k.Repos) == 0 {
		if requested != "" && requested != h.cfg.GitHubRepo {
			return "", fmt.Errorf("kind %s only works on %s", k.Name, h.cfg.GitHubRepo)
		}
		return h.cfg.GitHubRepo, nil
	}
	if requested == "" {
		return k.Repos[0], nil
	}
	if !slices.Contains(k.Repos, requested) {
		return "", fmt.Errorf("kind %s works on %s, not %s", k.Name, strings.Join(k.Repos, ", "), requested)
	}
	return requested, nil
}

// Submit queues a task. It returns the task's name, or ErrSkipped.
func (h *Harness) Submit(ctx context.Context, n NewTask) (string, error) {
	k, ok := h.kinds[n.Kind]
	if !ok {
		return "", fmt.Errorf("unknown kind %q", n.Kind)
	}
	repo, err := h.repoFor(k, n.Repo)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(n.Goal) == "" {
		return "", errors.New("goal is required")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	if n.Source != "" {
		for _, t := range h.tasks {
			if t.Source == n.Source && active(t.State) {
				return "", fmt.Errorf("%w: task %s is already working on it", ErrSkipped, t.Name)
			}
		}
		if at, ok := h.handled[n.Source]; ok && now.Sub(at) < h.cfg.Reinvestigate {
			return "", fmt.Errorf("%w: investigated at %s", ErrSkipped, at.Format(time.RFC3339))
		}
	}
	h.created = slices.DeleteFunc(h.created, func(c time.Time) bool { return now.Sub(c) >= time.Hour })
	if len(h.created) >= h.cfg.MaxTasksPerHour {
		h.saveMeta()
		if now.Sub(h.rateNotified) > time.Hour {
			h.rateNotified = now
			text := fmt.Sprintf("🤖 More than %d tasks in an hour; not starting %s and later ones.", h.cfg.MaxTasksPerHour, n.Title)
			go h.sendRaw(context.WithoutCancel(ctx), text)
		}
		return "", fmt.Errorf("%w: more than %d tasks in the last hour", ErrSkipped, h.cfg.MaxTasksPerHour)
	}
	name := n.Name
	if name == "" {
		name = n.Kind + "-" + slug(n.Title, 40) + "-" + randHex(3)
	}
	if _, exists := h.tasks[name]; exists {
		return "", fmt.Errorf("task %s already exists", name)
	}
	t := &Task{
		Name: name, Kind: n.Kind, Title: n.Title, Goal: n.Goal, Source: n.Source, Repo: repo,
		Token: randHex(24), State: Pending,
		Created: now, Inbox: []string{}, Sent: []int64{},
	}
	h.tasks[name] = t
	h.created = append(h.created, now)
	if n.Source != "" {
		h.handled[n.Source] = now
	}
	h.save(t)
	h.saveMeta()
	slog.Info("queued task", "task", name, "kind", n.Kind)
	return name, nil
}

// SourceResolved reports that the condition a source's task was started for
// has cleared, e.g. an alert resolved.
func (h *Harness) SourceResolved(ctx context.Context, source string) {
	h.mu.Lock()
	delete(h.handled, source)
	h.saveMeta()
	var notify []*Task
	for _, t := range h.tasks {
		if t.Source != source || !active(t.State) {
			continue
		}
		switch t.State {
		case Awaiting:
			t.State, t.WantDelete = Done, true
			notify = append(notify, t)
		case Pending:
			t.State, t.NeverStarted = Done, true
		default:
			t.Inbox = append(t.Inbox, "(automatic) The condition this task was started for has cleared.")
		}
		h.save(t)
	}
	h.mu.Unlock()
	for _, t := range notify {
		if err := h.TaskSend(ctx, t.Name, "**Resolved** It cleared on its own; closing this task."); err != nil {
			slog.Error("signal send failed", "err", err)
		}
	}
}

// ------------------------------------------------------------------ worker

// Run applies each kind's Gateways and Workspace, then starts, resumes,
// suspends and deletes tasks as their state asks, until ctx ends.
func (h *Harness) Run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		if err := h.step(ctx); err != nil {
			slog.Error("worker step failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (h *Harness) ensurePlatform(ctx context.Context, k *Kind) (string, error) {
	name, manifest := k.workspace(h.cfg.SelfURL, h.cfg.Version)
	h.mu.Lock()
	ready := h.workspaces[k.Name] == name
	h.mu.Unlock()
	if ready {
		return name, nil
	}
	for _, gw := range k.gateways {
		if err := h.ax.ApplyGateway(ctx, gw); err != nil {
			return "", err
		}
	}
	if err := h.ax.ApplyWorkspace(ctx, manifest); err != nil {
		return "", err
	}
	slog.Info("workspace is ready", "kind", k.Name, "workspace", name)
	h.mu.Lock()
	h.workspaces[k.Name] = name
	h.mu.Unlock()
	return name, nil
}

func (h *Harness) step(ctx context.Context) error {
	if infos, err := h.ax.Tasks(ctx); err != nil {
		slog.Warn("listing AX tasks; skipping reconciliation", "err", err)
	} else {
		h.reconcile(ctx, infos)
		if h.now().Sub(h.lastCleanup) > time.Hour {
			h.lastCleanup = h.now()
			if err := h.cleanup(ctx, infos); err != nil {
				slog.Warn("cleanup", "err", err)
			}
		}
	}
	now := h.now()
	h.mu.Lock()
	tasks := make([]Task, 0, len(h.tasks))
	running := 0
	for _, t := range h.tasks {
		tasks = append(tasks, *t)
		if t.State == Running {
			running++
		}
	}
	h.mu.Unlock()
	// oldest first, so a burst is worked through in order
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Created.Before(tasks[j].Created) })

	var errs []error
	for _, t := range tasks {
		age := now.Sub(t.Updated)
		switch {
		case t.NeverStarted && t.State == Done:
			if age > time.Hour {
				h.forget(t.Name)
			}
		case t.WantDelete || (t.State == Done && age > h.cfg.DoneTTL) || (t.State == Awaiting && age > h.cfg.AwaitingTTL):
			if err := h.ax.DeleteTask(ctx, t.Name); err != nil {
				errs = append(errs, fmt.Errorf("deleting %s: %w", t.Name, err))
				continue
			}
			h.forget(t.Name)
		case t.WantSuspend:
			err := h.ax.SuspendTask(ctx, t.Name)
			if err != nil {
				slog.Warn("suspending failed; leaving it as is", "task", t.Name, "err", err)
			}
			// a reply may have arrived while suspending; it is resumed next round
			h.update(t.Name, func(t *Task) { t.WantSuspend = false })
		case t.State == Pending && running < h.cfg.MaxRunning:
			k := h.kinds[t.Kind]
			if k == nil {
				errs = append(errs, fmt.Errorf("task %s has unknown kind %s", t.Name, t.Kind))
				continue
			}
			ws, err := h.ensurePlatform(ctx, k)
			if err != nil {
				errs = append(errs, fmt.Errorf("kind %s: %w", k.Name, err))
				continue
			}
			err = h.ax.CreateTask(ctx, h.taskSpec(k, &t, ws))
			if err == nil {
				err = h.ax.ResumeTask(ctx, t.Name)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("starting %s: %w", t.Name, err))
				h.failed(ctx, t.Name, "could not be started", err)
				continue
			}
			running++
			h.update(t.Name, func(t *Task) { t.State, t.Workspace, t.Failures = Running, ws, 0 })
		case t.State == Resuming && running < h.cfg.MaxRunning:
			if err := h.ax.ResumeTask(ctx, t.Name); err != nil {
				errs = append(errs, fmt.Errorf("resuming %s: %w", t.Name, err))
				h.failed(ctx, t.Name, "could not be resumed", err)
				continue
			}
			running++
			h.update(t.Name, func(t *Task) { t.State, t.Failures = Running, 0 })
		}
	}
	return errors.Join(errs...)
}

// maxFailures is how many consecutive failed starts or resumes close a task.
const maxFailures = 3

// failed counts a failed start or resume and closes the task after maxFailures.
func (h *Harness) failed(ctx context.Context, name, what string, err error) {
	var give bool
	h.update(name, func(t *Task) {
		t.Failures++
		if t.Failures >= maxFailures {
			give = true
			t.State, t.Failures = Done, 0
			if t.Workspace == "" {
				t.NeverStarted = true
			}
		}
	})
	if !give {
		return
	}
	msg := fmt.Sprintf("**What** The task %s after %d attempts: %s", what, maxFailures, truncate(err.Error(), 300))
	if err := h.TaskSend(ctx, name, msg); err != nil {
		slog.Error("signal send failed", "err", err)
	}
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// suspendGrace is how long a running task may be suspended in AX before axh
// treats it as stopped: a resume may still be on its way.
const suspendGrace = 2 * time.Minute

// reconcile closes running tasks whose sandbox crashed, vanished or stopped
// without ending its turn, and stops tasks that have been running with no
// activity for longer than RunTimeout. Each would otherwise hold a slot forever.
func (h *Harness) reconcile(ctx context.Context, infos []axapi.TaskInfo) {
	byName := make(map[string]axapi.TaskInfo, len(infos))
	for _, i := range infos {
		byName[i.Name] = i
	}
	now := h.now()
	type closing struct{ name, why string }
	var closed []closing
	h.mu.Lock()
	for name := range h.suspendedAt {
		if t, ok := h.tasks[name]; !ok || t.State != Running {
			delete(h.suspendedAt, name)
		}
	}
	for _, t := range h.tasks {
		if t.State != Running || t.WantSuspend {
			continue
		}
		info, ok := byName[t.Name]
		var why string
		switch {
		case !ok:
			why = "its sandbox no longer exists"
		case info.State == axapi.StateCrashed:
			why = "its sandbox crashed"
		case info.State == axapi.StateSuspended:
			if _, seen := h.suspendedAt[t.Name]; !seen {
				h.suspendedAt[t.Name] = now
			} else if now.Sub(h.suspendedAt[t.Name]) > suspendGrace {
				why = "its sandbox stopped without finishing the turn"
			}
		case now.Sub(t.Updated) > h.cfg.RunTimeout:
			why = fmt.Sprintf("it ran for %s with no activity, so I stopped it", h.cfg.RunTimeout)
			t.WantSuspend = true
		default:
			delete(h.suspendedAt, t.Name)
		}
		if why == "" {
			continue
		}
		delete(h.suspendedAt, t.Name)
		t.State = Done
		h.save(t)
		closed = append(closed, closing{t.Name, why})
	}
	h.mu.Unlock()
	for _, c := range closed {
		slog.Warn("closing task", "task", c.name, "reason", c.why)
		msg := fmt.Sprintf("**What** The agent stopped: %s.\n**Needs** Nothing; if it repeats, check `ax get task %s`.", c.why, c.name)
		if err := h.TaskSend(ctx, c.name, msg); err != nil {
			slog.Error("signal send failed", "err", err)
		}
	}
}

// cleanup deletes workspaces of a kind that are neither current nor used by
// a task axh tracks, and AX tasks axh created but no longer tracks.
func (h *Harness) cleanup(ctx context.Context, infos []axapi.TaskInfo) error {
	h.mu.Lock()
	used := map[string]bool{}
	tracked := map[string]bool{}
	for _, t := range h.tasks {
		tracked[t.Name] = true
		if t.Workspace != "" {
			used[t.Workspace] = true
		}
	}
	h.mu.Unlock()
	var errs []error
	for _, i := range infos {
		if i.Labels["axh-kind"] != "" && !tracked[i.Name] {
			slog.Info("deleting untracked task", "task", i.Name)
			if err := h.ax.DeleteTask(ctx, i.Name); err != nil {
				errs = append(errs, err)
			}
		}
	}
	names, err := h.ax.Workspaces(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, k := range h.kinds {
		current, _ := k.workspace(h.cfg.SelfURL, h.cfg.Version)
		own := regexp.MustCompile("^" + regexp.QuoteMeta(k.Name) + "-[0-9a-f]{10}$")
		for _, n := range names {
			if !own.MatchString(n) || n == current || used[n] {
				continue
			}
			slog.Info("deleting unused workspace", "kind", k.Name, "workspace", n)
			if err := h.ax.DeleteWorkspace(ctx, n); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (h *Harness) taskSpec(k *Kind, t *Task, workspace string) axapi.TaskSpec {
	env := map[string]string{
		"AXH_URL":        h.cfg.SelfURL,
		"AXH_TASK_TOKEN": t.Token,
		"AXH_OWNER":      h.cfg.OwnerName,
		"AXH_REPO":       t.Repo,
	}
	for key, v := range k.Env {
		env[key] = v
	}
	labels := map[string]string{"axh-kind": k.Name}
	if t.Source != "" {
		labels["axh-source"] = t.Source
	}
	return axapi.TaskSpec{
		Name: t.Name, Workspace: workspace, Gateway: k.Gateway, Goal: t.Goal,
		Command: k.Command, Env: env, Labels: labels, Debug: h.cfg.TaskDebug,
	}
}

// update applies fn to the stored task and saves it. A task deleted meanwhile is skipped.
func (h *Harness) update(name string, fn func(*Task)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.tasks[name]; ok {
		fn(t)
		h.save(t)
	}
}

func (h *Harness) forget(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.tasks, name)
	if err := h.store.DeleteTask(name); err != nil {
		slog.Error("deleting task record", "task", name, "err", err)
	}
}

// ------------------------------------------------------------------ owner

func (h *Harness) sendRaw(ctx context.Context, text string) {
	if _, err := h.msg.Send(ctx, text); err != nil {
		slog.Error("signal send failed", "err", err)
	}
}

var labelLine = regexp.MustCompile(`\s*\n\s*(\*\*[A-Z][A-Za-z]*\*\*)`)

// spaced puts a blank line before every **Label** section, however the agent wrote it.
func spaced(text string) string {
	return labelLine.ReplaceAllString(strings.TrimSpace(text), "\n\n$1")
}

// TaskSend sends a message on behalf of a task and records its timestamp, so
// a reply quoting it reaches the task.
func (h *Harness) TaskSend(ctx context.Context, name, text string) error {
	h.mu.Lock()
	t, ok := h.tasks[name]
	var title string
	if ok {
		title = t.Title
	}
	h.mu.Unlock()
	if !ok {
		return fmt.Errorf("no task %s", name)
	}
	text = spaced(text)
	ts, err := h.msg.Send(ctx, fmt.Sprintf("🤖 **%s**\n\n%s", title, text))
	if err != nil {
		return err
	}
	h.update(name, func(t *Task) {
		t.TurnSent = true
		t.Sent = append(t.Sent, ts)
		t.Messages = append(t.Messages, text)
		if len(t.Messages) > 5 {
			t.Messages = t.Messages[len(t.Messages)-5:]
		}
	})
	return nil
}

// OnMessage routes a message from the owner to the task it answers: the one
// whose message it quotes, or else the one that most recently asked.
func (h *Harness) OnMessage(ctx context.Context, m signal.Message) {
	h.mu.Lock()
	var target *Task
	if m.Quoted != 0 {
		for _, t := range h.tasks {
			if slices.Contains(t.Sent, m.Quoted) {
				target = t
				break
			}
		}
	}
	if target == nil {
		for _, t := range h.tasks {
			if (t.State == Awaiting || (t.State == Running && t.Asked)) && (target == nil || t.Updated.After(target.Updated)) {
				target = t
			}
		}
	}
	if target == nil || target.NeverStarted {
		h.mu.Unlock()
		h.sendRaw(ctx, "🤖 No agent task is waiting for a reply. Quote one of my messages to continue that task.")
		return
	}
	proposal := target.Proposal
	target.Proposal = nil
	target.Asked = false
	if target.State == Awaiting || target.State == Done {
		target.State, target.WantDelete = Resuming, false
	}
	h.save(target)
	name := target.Name
	h.mu.Unlock()

	owner := h.cfg.OwnerName
	var note string
	switch {
	case proposal != nil && h.approve.MatchString(m.Text):
		// run outside the lock: it calls the Kubernetes API
		result, err := h.actor.Run(ctx, *proposal)
		if err != nil {
			slog.Error("approved action failed", "task", name, "action", proposal.String(), "err", err)
			note = fmt.Sprintf("(automatic) %s approved your proposal (%s) but carrying it out failed: %v. The reply was: %q.", owner, proposal, err, m.Text)
		} else {
			slog.Info("ran approved action", "task", name, "action", proposal.String(), "result", result)
			note = fmt.Sprintf("(automatic) %s approved your proposal and it was carried out: %s; %s. The reply was: %q. Verify that it fixed the problem, then report.", owner, proposal, result, m.Text)
		}
	case proposal != nil:
		note = fmt.Sprintf("%s did not approve your proposal (%s); nothing was changed. The reply was: %s", owner, proposal, m.Text)
	default:
		note = m.Text
	}
	h.update(name, func(t *Task) { t.Inbox = append(t.Inbox, note) })
	slog.Info("queued a reply", "task", name)
}

// ------------------------------------------------------------------ agent API

// TaskByToken returns the name of the task holding token.
func (h *Harness) TaskByToken(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, t := range h.tasks {
		if subtle.ConstantTimeCompare([]byte(t.Token), []byte(token)) == 1 {
			return t.Name, true
		}
	}
	return "", false
}

// UserError is a mistake by the agent; its message tells the agent what to fix.
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }

func (h *Harness) checkLength(text string) error {
	if strings.TrimSpace(text) == "" {
		return &UserError{"text is required"}
	}
	if n := len([]rune(text)); n > h.cfg.MaxMessageChars {
		return &UserError{fmt.Sprintf("the message is %d characters; the limit is %d. Shorten it and send again.", n, h.cfg.MaxMessageChars)}
	}
	return nil
}

// Notify sends the agent's message; with ask, the task waits for a reply.
func (h *Harness) Notify(ctx context.Context, name, text string, ask bool) error {
	if err := h.checkLength(text); err != nil {
		return err
	}
	if err := h.TaskSend(ctx, name, text); err != nil {
		return err
	}
	if ask {
		h.update(name, func(t *Task) { t.Asked = true })
	}
	return nil
}

// Propose sends the agent's message with an action the owner can approve.
func (h *Harness) Propose(ctx context.Context, name string, a kube.Action, text string) error {
	if err := a.Validate(h.cfg.ProtectedNamespace); err != nil {
		return &UserError{err.Error()}
	}
	if err := h.checkLength(text); err != nil {
		return err
	}
	msg := fmt.Sprintf("%s\n**Proposed** %s %s `%s/%s`\nReply **yes** to run it, or say what to do instead.", text, a.Type, a.Kind, a.Namespace, a.Name)
	if err := h.TaskSend(ctx, name, msg); err != nil {
		return err
	}
	h.update(name, func(t *Task) { t.Proposal, t.Asked = &a, true })
	return nil
}

// Inbox returns and clears the replies queued for a task.
func (h *Harness) Inbox(name string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.tasks[name]
	if !ok || len(t.Inbox) == 0 {
		return []string{}
	}
	msgs := t.Inbox
	t.Inbox = []string{}
	h.save(t)
	return msgs
}

// TurnStart is called by the agent loop before each turn.
func (h *Harness) TurnStart(name string) {
	h.update(name, func(t *Task) { t.TurnSent = false })
}

// TurnSent reports whether the task sent a message since its turn started.
func (h *Harness) TurnSent(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.tasks[name]
	return ok && t.TurnSent
}

// TurnDone is called by the agent loop after a turn. It returns true if more
// replies arrived and the loop should continue; otherwise the task is
// suspended, waiting for a reply if it asked a question.
func (h *Harness) TurnDone(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.tasks[name]
	if !ok {
		return false
	}
	if len(t.Inbox) > 0 {
		return true
	}
	t.State = Done
	if t.Asked {
		t.State = Awaiting
	}
	t.WantSuspend = true
	h.save(t)
	return false
}

// RepoEnabled reports whether pull requests are configured.
func (h *Harness) RepoEnabled() bool { return h.repo != nil && h.repo.Enabled() }

// RepoTarball returns the commit of main of the task's repository and a tarball of it.
func (h *Harness) RepoTarball(ctx context.Context, name string) (string, io.ReadCloser, error) {
	h.mu.Lock()
	t, ok := h.tasks[name]
	var repo string
	if ok {
		repo = t.Repo
	}
	h.mu.Unlock()
	if !ok {
		return "", nil, fmt.Errorf("no task %s", name)
	}
	if repo == "" {
		repo = h.cfg.GitHubRepo
	}
	return h.repo.MainTarball(ctx, repo)
}

// PullRequest opens or updates the task's pull request.
func (h *Harness) PullRequest(ctx context.Context, name string, pr *github.PullRequest) (string, error) {
	h.mu.Lock()
	t, ok := h.tasks[name]
	if !ok {
		h.mu.Unlock()
		return "", fmt.Errorf("no task %s", name)
	}
	k := h.kinds[t.Kind]
	prefixes := h.cfg.PRPathPrefixes
	if k.PRPaths != nil {
		prefixes = k.PRPaths
	}
	if err := github.Validate(pr, prefixes); err != nil {
		h.mu.Unlock()
		return "", &UserError{err.Error()}
	}
	if t.PRCalls >= h.maxPRs {
		h.mu.Unlock()
		return "", &UserError{"pull request limit for this task reached"}
	}
	t.PRCalls++
	h.save(t)
	repo := t.Repo
	if repo == "" {
		repo = h.cfg.GitHubRepo
	}
	footer := strings.TrimSpace(fmt.Sprintf("Opened by the %s while working on `%s` (task `%s`). %s", k.Agent, t.Title, t.Name, k.PRNote))
	h.mu.Unlock()
	url, err := h.repo.Open(ctx, repo, pr, k.BranchPrefix+name, footer)
	if err != nil {
		return "", err
	}
	h.update(name, func(t *Task) { t.PR = url })
	slog.Info("pull request", "task", name, "url", url)
	return url, nil
}

// ------------------------------------------------------------------ status

// Summary is a task as shown by /status and the API: no token or goal.
type Summary struct {
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	Title    string    `json:"title"`
	Repo     string    `json:"repo,omitempty"`
	State    string    `json:"state"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
	Asked    bool      `json:"asked"`
	Proposal string    `json:"proposal,omitempty"`
	PR       string    `json:"pr,omitempty"`
	Messages []string  `json:"messages,omitempty"`
}

// Tasks lists all tasks, newest first.
func (h *Harness) Tasks() []Summary {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Summary, 0, len(h.tasks))
	for _, t := range h.tasks {
		s := Summary{Name: t.Name, Kind: t.Kind, Title: t.Title, Repo: t.Repo, State: t.State, Created: t.Created,
			Updated: t.Updated, Asked: t.Asked, PR: t.PR, Messages: t.Messages}
		if t.Proposal != nil {
			s.Proposal = t.Proposal.String()
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

// Workspaces returns the ready workspace of each kind.
func (h *Harness) Workspaces() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return maps.Clone(h.workspaces)
}
