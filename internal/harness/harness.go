// Package harness is the task engine asre and ard are built on. It queues
// agent tasks, starts and resumes their AX sandboxes within limits, relays
// their messages to the owner on Signal, routes the owner's replies back, and
// carries out what the owner approves. An application adds what is its own
// through Options.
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
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dr00tb/kubernetes-agents/internal/axapi"
	"github.com/dr00tb/kubernetes-agents/internal/config"
	"github.com/dr00tb/kubernetes-agents/internal/github"
	"github.com/dr00tb/kubernetes-agents/internal/signal"
	"github.com/dr00tb/kubernetes-agents/internal/store"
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
	Title     string    `json:"title"`
	Goal      string    `json:"goal"`
	Source    string    `json:"source,omitempty"` // dedup key, e.g. an alert fingerprint
	Repo      string    `json:"repo,omitempty"`   // owner/name the task's pull requests go to
	Role      string    `json:"role,omitempty"`   // which of the agents runs it
	Group     string    `json:"group,omitempty"`  // the task this one helps; it is cancelled and deleted with it
	Ref       string    `json:"ref,omitempty"`    // branch the task fetches instead of the default one
	Token     string    `json:"token"`
	State     string    `json:"state"`
	Workspace string    `json:"workspace,omitempty"`
	Created   time.Time `json:"created"`
	Updated   time.Time `json:"updated"`

	Inbox []string `json:"inbox"`
	// Unread are the owner's messages the agent has not picked up yet; each
	// gets a read receipt when it does.
	Unread []int64 `json:"unread,omitempty"`
	// Progress is the turn now running, or the last one.
	Progress *Progress `json:"progress,omitempty"`
	// Files are what the owner attached to messages for this task. The agent
	// loop puts them in the workspace's attachments directory before a turn.
	Files    []File    `json:"files,omitempty"`
	Sent     []int64   `json:"sent"`
	Messages []string  `json:"messages,omitempty"` // the last few, for /status
	Asked    bool      `json:"asked"`
	Proposal *Proposal `json:"proposal,omitempty"`
	PRCalls  int       `json:"prCalls,omitempty"`
	PR       string    `json:"pr,omitempty"`
	TurnSent bool      `json:"turnSent,omitempty"` // a message was sent since the turn started
	Failures int       `json:"failures,omitempty"` // consecutive failed starts or resumes
	// PRPaths, if set, replaces the agent's limit on what pull requests may change.
	PRPaths []string `json:"prPaths,omitempty"`
	// Vars is the application's own record about the task.
	Vars map[string]string `json:"vars,omitempty"`

	WantSuspend  bool `json:"wantSuspend,omitempty"`
	WantDelete   bool `json:"wantDelete,omitempty"`
	NeverStarted bool `json:"neverStarted,omitempty"`
}

// Messenger delivers messages to the owner.
type Messenger interface {
	Send(ctx context.Context, text string) (int64, error)
}

// Repo opens pull requests.
type Repo interface {
	Enabled() bool
	Tarball(ctx context.Context, repo, ref string) (string, io.ReadCloser, error)
	Open(ctx context.Context, repo string, pr *github.PullRequest, branch, footer string) (string, error)
}

// Harness is safe for concurrent use.
type Harness struct {
	cfg     *config.Config
	ax      axapi.Sandbox
	store   *store.Store
	msg     Messenger
	opts    Options
	actions map[string]Action
	tools   map[string]Tool
	repo    Repo
	agents  map[string]*Agent // by role
	now     func() time.Time

	ownWorkspace *regexp.Regexp // the names of the workspaces this application creates

	wake chan struct{} // tells the worker there is something to do before its next tick

	mu           sync.Mutex
	tasks        map[string]*Task
	handled      map[string]time.Time // source -> when a task was last started for it
	created      []time.Time          // task starts in the last hour
	rateNotified time.Time
	workspaces   map[string]string // by role: the workspace tasks start from, once all are ready
	lastCleanup  time.Time
	suspendedAt  map[string]time.Time // running tasks AX reports suspended, since when
	listening    bool                 // connected to Signal's incoming messages
	heard        time.Time            // when asre last knew it was listening
}

// approval matches a reply that is an approval and nothing else. A reply with
// anything more ("ok, but wait until tonight") goes back to the agent as not
// approved: an approved action runs against the cluster.
var approval = regexp.MustCompile(`(?i)^(?:(?:yes|yep|yeah|y|ok|okay|sure|approved?|go ahead|go|do it|please|👍)[\s,.!]*)+$`)

// Options adapt the engine to an application. All of them are optional.
type Options struct {
	// Actions are what agents may propose to the owner.
	Actions []Action
	// Tools are what agents may do without asking.
	Tools []Tool
	// Submitting sees a task before it is queued, and may complete or refuse
	// it. It is not called for a task that helps another (NewTask.Group).
	Submitting func(n *NewTask) error
	// Starting is called before a task's sandbox is created. An error counts
	// as a failed start, so it must be safe to call again.
	Starting func(ctx context.Context, t Task) error
	// Deleted is called once a task and its sandbox are gone, possibly for
	// several tasks at once.
	Deleted func(ctx context.Context, t Task)
	// Intake sees a message from the owner that quotes nothing before it is
	// routed to a task. Returning true consumes it.
	// Its timestamp and attachments are for NewTask.
	Intake func(ctx context.Context, m signal.Message) bool
}

// New loads the stored state. agents are the agents tasks can run, by role;
// an application with one agent gives it the role "".
func New(cfg *config.Config, sb axapi.Sandbox, st *store.Store, msg Messenger, repo Repo, agents map[string]*Agent, opts Options) (*Harness, error) {
	if len(agents) == 0 {
		return nil, errors.New("no agent is configured")
	}
	h := &Harness{
		cfg: cfg, ax: sb, store: st, msg: msg, repo: repo, agents: agents, opts: opts,
		actions:      map[string]Action{},
		tools:        map[string]Tool{},
		ownWorkspace: regexp.MustCompile("^" + regexp.QuoteMeta(cfg.App) + "-[0-9a-f]{10}$"),
		now:          time.Now,
		wake:         make(chan struct{}, 1),
		tasks:        map[string]*Task{},
		handled:      map[string]time.Time{},
		suspendedAt:  map[string]time.Time{},
	}
	err := st.Tasks(func(data []byte) error {
		t := &Task{}
		if err := json.Unmarshal(data, t); err != nil {
			return err
		}
		// a proposal stored by 0.3 has no parameters to run it with; the
		// owner's answer then reaches the agent as an ordinary reply
		if t.Proposal != nil && t.Proposal.Params == nil {
			t.Proposal = nil
		}
		h.tasks[t.Name] = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, a := range opts.Actions {
		h.actions[a.Name] = a
	}
	for _, t := range opts.Tools {
		h.tools[t.Name] = t
	}
	if err := st.Get("handled", &h.handled); err != nil {
		return nil, err
	}
	if err := st.Get("created", &h.created); err != nil {
		return nil, err
	}
	if err := st.Get("heard", &h.heard); err != nil {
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

// saveMeta persists what deduplication and the rate limit remember. Called with h.mu held.
func (h *Harness) saveMeta() {
	if err := h.store.Put("handled", h.handled); err != nil {
		slog.Error("saving state", "key", "handled", "err", err)
	}
	if err := h.store.Put("created", h.created); err != nil {
		slog.Error("saving state", "key", "created", "err", err)
	}
}

// kick wakes the worker, so a new task or a reply does not wait for the next tick.
func (h *Harness) kick() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// ------------------------------------------------------------------ submit

// NewTask describes a task to start.
// File is an attachment from the owner, under the name the agent sees.
type File struct {
	Name string `json:"name"` // unique in the task, safe as a file name
	ID   string `json:"id"`   // the messenger's
	Type string `json:"type"`
	Size int64  `json:"size"`
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// attach records attachments on t and returns what to tell the agent about
// them, or "". Call it with h.mu held, or before t is shared.
func attach(t *Task, atts []signal.Attachment, prefix string) string {
	if len(atts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nAttached, in /workspace/attachments (the Read tool opens images and PDFs):")
	for _, a := range atts {
		name := strings.Trim(unsafeName.ReplaceAllString(filepath.Base(a.Name), "-"), ".-")
		if a.Name == "" || name == "" {
			name = strings.Trim(unsafeName.ReplaceAllString(a.ID, "-"), ".-")
		}
		if len(name) > 80 {
			name = name[len(name)-80:]
		}
		name = fmt.Sprintf("%d-%s", len(t.Files)+1, name)
		t.Files = append(t.Files, File{Name: name, ID: a.ID, Type: a.Type, Size: a.Size})
		fmt.Fprintf(&b, "\n- %s (%s, %d kB)", name, a.Type, (a.Size+999)/1000)
	}
	// a task started before attachments existed runs an agent that does not
	// fetch them
	b.WriteString("\nIf one is not there, fetch it: curl -fsS --create-dirs -H \"X-Task-Token: $" + prefix + "TASK_TOKEN\" -o /workspace/attachments/NAME \"$" + prefix + "URL/task/attachments/NAME\"")
	return b.String()
}

// Files lists what the owner has attached for a task.
func (h *Harness) Files(name string) []File {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.tasks[name]; ok && len(t.Files) > 0 {
		return slices.Clone(t.Files)
	}
	return []File{}
}

// OpenFile opens one of a task's attachments by the name Files gives it.
func (h *Harness) OpenFile(ctx context.Context, name, file string) (io.ReadCloser, File, error) {
	for _, f := range h.Files(name) {
		if f.Name != file {
			continue
		}
		src, ok := h.msg.(interface {
			Attachment(ctx context.Context, id string) (io.ReadCloser, error)
		})
		if !ok {
			return nil, f, errors.New("attachments are not available")
		}
		body, err := src.Attachment(ctx, f.ID)
		return body, f, err
	}
	return nil, File{}, &UserError{Msg: "no such attachment: " + file}
}

type NewTask struct {
	Title  string // header of every message the task sends
	Goal   string // the agent's first prompt
	Source string // optional: one task per source at a time, see Config.Reinvestigate
	Name   string // optional; generated from Title when empty
	Repo   string // optional; the agent's first repository when empty
	Role   string // which agent runs it; the application's only one when empty

	// Group names the task this one helps. Such a task is cancelled and
	// deleted with it, and does not count towards the hourly limit.
	Group   string
	Ref     string            // branch to fetch instead of the default one
	PRPaths []string          // replaces the agent's limit on what pull requests may change
	Vars    map[string]string // the application's own record about the task

	// Received is the timestamp of the owner's message that asked for the
	// task, if one did: it is marked read when the agent starts on it.
	Received int64
	// Attachments came with that message. The goal is told where they are.
	Attachments []signal.Attachment
}

// ErrSkipped means the task was not created on purpose: one is already active
// for the source, it was investigated recently, or the hourly limit is reached.
var ErrSkipped = errors.New("skipped")

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Slug reduces s to at most n characters of a-z, 0-9 and single dashes.
func Slug(s string, n int) string {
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

// repoFor picks the repository a task works on: the requested one if the
// agent may work on it, else the agent's first, if it has any.
func (h *Harness) repoFor(role, requested string) (string, error) {
	agent, ok := h.agents[role]
	if !ok {
		return "", fmt.Errorf("there is no agent for the role %q", role)
	}
	repos := agent.Repos
	switch {
	case requested == "" && len(repos) == 0:
		return "", nil
	case requested == "":
		return repos[0], nil
	case !slices.Contains(repos, requested):
		return "", fmt.Errorf("%s is not one of the agent's repositories (%s)", requested, strings.Join(repos, ", "))
	}
	return requested, nil
}

// Submit queues a task. It returns the task's name, or ErrSkipped.
func (h *Harness) Submit(ctx context.Context, n NewTask) (string, error) {
	if strings.TrimSpace(n.Goal) == "" {
		return "", errors.New("goal is required")
	}
	if h.opts.Submitting != nil && n.Group == "" {
		if err := h.opts.Submitting(&n); err != nil {
			return "", err
		}
	}
	repo, err := h.repoFor(n.Role, n.Repo)
	if err != nil {
		return "", err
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
	if n.Group == "" && len(h.created) >= h.cfg.MaxTasksPerHour {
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
		name = "task-" + Slug(n.Title, 40) + "-" + randHex(3)
	}
	if _, exists := h.tasks[name]; exists {
		return "", fmt.Errorf("task %s already exists", name)
	}
	t := &Task{
		Name: name, Title: n.Title, Goal: n.Goal, Source: n.Source, Repo: repo,
		Role: n.Role, Group: n.Group, Ref: n.Ref, PRPaths: n.PRPaths, Vars: n.Vars,
		Token: randHex(24), State: Pending,
		Created: now, Inbox: []string{}, Sent: []int64{},
	}
	if n.Received != 0 {
		t.Unread = []int64{n.Received}
	}
	t.Goal += attach(t, n.Attachments, h.cfg.Prefix())
	h.tasks[name] = t
	if n.Group == "" {
		h.created = append(h.created, now)
	}
	// sources that never resolved would otherwise be remembered forever
	maps.DeleteFunc(h.handled, func(_ string, at time.Time) bool { return now.Sub(at) >= h.cfg.Reinvestigate })
	if n.Source != "" {
		h.handled[n.Source] = now
	}
	h.save(t)
	h.saveMeta()
	h.kick()
	slog.Info("queued task", "task", name)
	return name, nil
}

// SourceResolved reports that the condition a source's task was started for
// has cleared, e.g. an alert resolved.
func (h *Harness) SourceResolved(ctx context.Context, source string) {
	h.mu.Lock()
	delete(h.handled, source)
	h.saveMeta()
	var notify []string
	for _, t := range h.tasks {
		if t.Source != source || !active(t.State) {
			continue
		}
		switch t.State {
		case Awaiting:
			// deleted once the owner has been told: the message needs the task
			t.State = Done
			notify = append(notify, t.Name)
		case Pending:
			t.State, t.NeverStarted = Done, true
		default:
			t.Inbox = append(t.Inbox, "(automatic) The condition this task was started for has cleared.")
		}
		h.save(t)
	}
	h.mu.Unlock()
	for _, name := range notify {
		h.taskSend(ctx, name, "**Resolved** It cleared on its own; closing this task.")
		h.update(name, func(t *Task) {
			if t.State == Done { // unless the owner replied meanwhile
				t.WantDelete = true
			}
		})
	}
	h.kick()
}

// ------------------------------------------------------------------ worker

// Run prepares the Gateways and the Workspace in the background, and starts, resumes, suspends and deletes tasks as their state asks, until ctx
// ends. It works every five seconds, and at once when a task or a reply arrives.
func (h *Harness) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { h.keepPreparing(ctx) })
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		if err := h.step(ctx); err != nil && ctx.Err() == nil {
			slog.Error("worker step failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-h.wake:
		}
	}
}

// keepPreparing calls prepare until it succeeds. Building a workspace takes
// minutes, so it happens here, ahead of the first task and off the worker's
// path. Until it succeeds tasks stay queued, so the owner is told once it has
// failed a few times in a row (a single failure is usually ax-server not
// being reachable yet, right after a start) and again when it recovers.
func (h *Harness) keepPreparing(ctx context.Context) {
	const tellAfter = 3
	wait := 30 * time.Second
	for attempt := 1; ; attempt++ {
		err := h.prepare(ctx)
		if err == nil {
			if attempt > tellAfter {
				h.sendRaw(ctx, "🤖 The agent's workspace is ready now; waiting tasks are starting.")
			}
			h.kick()
			return
		}
		if ctx.Err() != nil {
			return
		}
		slog.Error("preparing workspace", "attempt", attempt, "retry", wait.String(), "err", err)
		if attempt == tellAfter {
			h.sendRaw(ctx, fmt.Sprintf("🤖 The agent's workspace could not be prepared, so tasks are waiting. I keep trying.\n\n%s", truncate(err.Error(), 300)))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, 10*time.Minute)
	}
}

// prepare applies every agent's Gateways and Workspace, and records the
// workspaces as ready once all of them are.
func (h *Harness) prepare(ctx context.Context) error {
	ready := map[string]string{}
	for _, role := range slices.Sorted(maps.Keys(h.agents)) {
		agent := h.agents[role]
		name, manifest := agent.workspace(h.cfg)
		for _, gw := range agent.gateways {
			if err := h.ax.ApplyGateway(ctx, gw); err != nil {
				return err
			}
		}
		if err := h.ax.ApplyWorkspace(ctx, manifest); err != nil {
			return err
		}
		slog.Info("workspace is ready", "workspace", name, "role", role)
		ready[role] = name
	}
	h.mu.Lock()
	h.workspaces = ready
	h.mu.Unlock()
	return nil
}

// step reconciles with AX, then makes the lifecycle call each task is due.
// The calls of one step run side by side: a slow start does not hold up a
// suspend, and a burst of tasks starts together.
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
	workspaces := h.workspaces
	// a heartbeat, so that after a crash asre knows since when it has been deaf
	if h.listening && now.Sub(h.heard) >= 15*time.Second {
		h.markHeard(now)
	}
	h.mu.Unlock()
	// oldest first, so a burst is worked through in order
	slices.SortFunc(tasks, func(a, b Task) int { return a.Created.Compare(b.Created) })

	var (
		wg   sync.WaitGroup
		emu  sync.Mutex
		errs []error
	)
	call := func(what string, fn func() error) {
		wg.Go(func() {
			if err := fn(); err != nil {
				emu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", what, err))
				emu.Unlock()
			}
		})
	}
	for _, t := range tasks {
		age := now.Sub(t.Updated)
		switch {
		case t.NeverStarted && t.State == Done:
			if age > time.Hour || t.WantDelete {
				h.forget(ctx, t)
			}
		case t.WantDelete || (t.State == Done && age > h.cfg.DoneTTL) || (t.State == Awaiting && age > h.cfg.AwaitingTTL):
			call("deleting "+t.Name, func() error {
				if err := h.ax.DeleteTask(ctx, t.Name); err != nil {
					return err
				}
				h.forget(ctx, t)
				return nil
			})
		case t.WantSuspend:
			call("suspending "+t.Name, func() error {
				err := h.ax.SuspendTask(ctx, t.Name)
				// a failed suspend is not retried: reconciliation deals with a
				// sandbox that is still up. A reply that arrived meanwhile is
				// resumed next round.
				h.update(t.Name, func(t *Task) { t.WantSuspend = false })
				return err
			})
		// pending tasks wait while the workspaces are still being prepared
		case t.State == Pending && workspaces[t.Role] != "" && running < h.cfg.MaxRunning:
			running++
			ws := workspaces[t.Role]
			call("starting "+t.Name, func() error {
				var err error
				if h.opts.Starting != nil {
					err = h.opts.Starting(ctx, t)
				}
				if err == nil {
					err = h.ax.CreateTask(ctx, h.taskSpec(&t, ws))
				}
				if err == nil {
					err = h.ax.ResumeTask(ctx, t.Name)
				}
				if err != nil {
					h.failed(ctx, t.Name, "could not be started", err)
					return err
				}
				h.update(t.Name, func(t *Task) {
					t.Workspace, t.Failures = ws, 0
					if t.State == Pending { // not cancelled meanwhile
						t.State = Running
					}
				})
				return nil
			})
		case t.State == Resuming && running < h.cfg.MaxRunning:
			running++
			call("resuming "+t.Name, func() error {
				if err := h.ax.ResumeTask(ctx, t.Name); err != nil {
					h.failed(ctx, t.Name, "could not be resumed", err)
					return err
				}
				h.update(t.Name, func(t *Task) {
					t.Failures = 0
					if t.State == Resuming { // not cancelled meanwhile
						t.State = Running
					}
				})
				return nil
			})
		}
	}
	wg.Wait()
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
	h.taskSend(ctx, name, fmt.Sprintf("**What** The task %s after %d attempts: %s", what, maxFailures, truncate(err.Error(), 300)))
}

// truncate cuts s to at most n characters, ending in an ellipsis if it was longer.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// suspendGrace is how long a running task may be suspended in AX before asre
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
		h.taskSend(ctx, c.name, fmt.Sprintf("**What** The agent stopped: %s.\n**Needs** Nothing; if it repeats, check `ax get task %s`.", c.why, c.name))
	}
}

// cleanup deletes the application's workspaces that are neither current nor
// used by a task it tracks, and AX tasks it created but no longer tracks.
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
		if i.Labels[h.ownLabel()] != "" && !tracked[i.Name] {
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
	for _, agent := range h.agents {
		current, _ := agent.workspace(h.cfg)
		used[current] = true
	}
	for _, n := range names {
		if !h.ownWorkspace.MatchString(n) || used[n] {
			continue
		}
		slog.Info("deleting unused workspace", "workspace", n)
		if err := h.ax.DeleteWorkspace(ctx, n); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ownLabel marks the AX tasks the application created, e.g. asre-task.
func (h *Harness) ownLabel() string { return h.cfg.App + "-task" }

func (h *Harness) taskSpec(t *Task, workspace string) axapi.TaskSpec {
	k := h.agents[t.Role]
	p := h.cfg.Prefix()
	env := map[string]string{
		p + "URL":          h.cfg.SelfURL,
		p + "TASK":         t.Name,
		p + "TASK_TOKEN":   t.Token,
		p + "OWNER":        h.cfg.OwnerName,
		p + "REPO":         t.Repo,
		p + "TURN_TIMEOUT": h.cfg.TurnTimeout.String(),
	}
	maps.Copy(env, k.Env)
	labels := map[string]string{h.ownLabel(): "true"}
	if t.Source != "" {
		labels[h.cfg.App+"-source"] = t.Source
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

// forget drops the record of t, whose sandbox is gone, and marks the tasks
// that helped it for deletion.
func (h *Harness) forget(ctx context.Context, t Task) {
	h.mu.Lock()
	delete(h.tasks, t.Name)
	if err := h.store.DeleteTask(t.Name); err != nil {
		slog.Error("deleting task record", "task", t.Name, "err", err)
	}
	for _, o := range h.tasks {
		if o.Group == t.Name && !o.WantDelete {
			o.State, o.WantDelete, o.WantSuspend = Done, true, false
			h.save(o)
		}
	}
	h.mu.Unlock()
	if h.opts.Deleted != nil {
		h.opts.Deleted(ctx, t)
	}
}

// Task returns a copy of the task of that name.
func (h *Harness) Task(name string) (Task, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.tasks[name]
	if !ok {
		return Task{}, false
	}
	return *t, true
}

// SetVar records a value of the application's about a task. Saving also
// counts as activity, which keeps a long turn from being stopped as idle.
func (h *Harness) SetVar(name, key, value string) {
	h.update(name, func(t *Task) {
		if t.Vars == nil {
			t.Vars = map[string]string{}
		}
		t.Vars[key] = value
	})
}

// Tell queues text as the next message for a task, and resumes the task if
// it is suspended.
func (h *Harness) Tell(name, text string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.tasks[name]
	if !ok || t.WantDelete || t.NeverStarted {
		return fmt.Errorf("%w: %s", ErrNoTask, name)
	}
	t.Inbox = append(t.Inbox, text)
	if t.State == Awaiting || t.State == Done {
		t.State = Resuming
	}
	h.save(t)
	h.kick()
	return nil
}

// ------------------------------------------------------------------ owner

// read sends the owner read receipts, if the messenger can. They are a
// courtesy: a failure is logged and nothing else.
func (h *Harness) read(ctx context.Context, timestamps []int64) {
	r, ok := h.msg.(interface {
		Read(ctx context.Context, timestamps []int64) error
	})
	if !ok || len(timestamps) == 0 || (len(timestamps) == 1 && timestamps[0] == 0) {
		return
	}
	if err := r.Read(ctx, timestamps); err != nil {
		slog.Warn("signal read receipt failed", "err", err)
	}
}

// pickedUp marks the owner's messages a task was waiting to read as read.
// Call it with h.mu held; the receipts are sent in the background.
func (h *Harness) pickedUp(t *Task) {
	if len(t.Unread) == 0 {
		return
	}
	ts := t.Unread
	t.Unread = nil
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		h.read(ctx, ts)
	}()
}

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

// taskSend is TaskSend for messages asre itself sends about a task; a failure is logged.
func (h *Harness) taskSend(ctx context.Context, name, text string) {
	if err := h.TaskSend(ctx, name, text); err != nil {
		slog.Error("signal send failed", "task", name, "err", err)
	}
}

var (
	cancelWord = regexp.MustCompile(`(?i)^cancel[.!]*$`)
	statusWord = regexp.MustCompile(`(?i)^status[.!?]*$`)
)

// expectsReply reports whether the task asked the owner something.
func (t *Task) expectsReply() bool {
	return t.State == Awaiting || (t.State == Running && t.Asked)
}

// statusText lists the active tasks, oldest first, for the owner on Signal.
func (h *Harness) statusText() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var tasks []*Task
	for _, t := range h.tasks {
		if active(t.State) {
			tasks = append(tasks, t)
		}
	}
	slices.SortFunc(tasks, func(a, b *Task) int { return a.Created.Compare(b.Created) })
	var b strings.Builder
	if len(tasks) == 0 {
		b.WriteString("🤖 No active tasks.")
	} else {
		b.WriteString("🤖 **Tasks**\n")
	}
	now := h.now()
	for _, t := range tasks {
		state := map[string]string{Pending: "queued", Running: h.agents[t.Role].Doing, Awaiting: "waiting for your reply", Resuming: "resuming"}[t.State]
		if t.State == Running && t.Asked {
			state = "waiting for your reply"
		}
		fmt.Fprintf(&b, "\n**%s** %s, started %s ago", t.Title, state, age(now.Sub(t.Created)))
		if t.PR != "" {
			b.WriteString(", " + t.PR)
		}
		if t.State == Running && !t.Asked && t.Progress != nil && t.Progress.Tokens > 0 {
			b.WriteString("\n" + t.Progress.summary(now))
		}
	}
	if len(h.workspaces) == 0 {
		b.WriteString("\n\nThe workspace is still being prepared; tasks start once it is ready.")
	}
	return b.String()
}

// age formats d coarsely: 40s, 12m, 5h, 3d.
func age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// markHeard records that asre is, or just stopped, listening. Called with h.mu held.
func (h *Harness) markHeard(now time.Time) {
	h.heard = now
	if err := h.store.Put("heard", now); err != nil {
		slog.Error("saving state", "key", "heard", "err", err)
	}
}

// deafNotice is how long asre must have been unable to hear Signal before it
// says so: shorter gaps are reconnects nobody replies within.
const deafNotice = 30 * time.Second

// SignalState is called when asre starts or stops hearing the owner's
// messages. Signal keeps no history for asre to catch up on, so after a gap
// (a restart, signal-cli being down) a reply sent meanwhile is lost; if a
// task is waiting for one, the owner is told to send it again.
func (h *Harness) SignalState(ctx context.Context, connected bool) {
	h.mu.Lock()
	now := h.now()
	var gap time.Duration
	if connected && !h.heard.IsZero() {
		gap = now.Sub(h.heard)
	}
	h.listening = connected
	h.markHeard(now)
	waiting := false
	for _, t := range h.tasks {
		waiting = waiting || t.expectsReply()
	}
	h.mu.Unlock()
	if gap > deafNotice && waiting {
		h.sendRaw(ctx, fmt.Sprintf("🤖 I could not hear Signal for the last %s. If you replied to a task in that time, send it again.", age(gap)))
	}
}

// ErrNoTask means there is no task of that name.
var ErrNoTask = errors.New("no such task")

// Cancel ends a task whatever it is doing: its sandbox is deleted and the
// task forgotten, along with the tasks that help it; cancelling one of those
// cancels the task it helps. Its alert stays handled, so it is not
// investigated again until it resolves and fires anew.
func (h *Harness) Cancel(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.tasks[name]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNoTask, name)
	}
	if root, ok := h.tasks[t.Group]; ok {
		t, name = root, root.Name
	}
	for _, o := range h.tasks {
		if o != t && o.Group != name {
			continue
		}
		o.State, o.WantDelete, o.WantSuspend = Done, true, false
		o.Asked, o.Proposal, o.Inbox = false, nil, []string{}
		h.save(o)
	}
	h.kick()
	slog.Info("cancelled task", "task", name)
	return nil
}

// OnMessage routes a message from the owner to the task it answers: the one
// whose message it quotes, or else the one that most recently asked.
//
// A message that says only "cancel" cancels that task instead; when no task
// asked anything, it cancels the one task there is. One that says only
// "status", quoting nothing, is answered with the list of active tasks.
func (h *Harness) OnMessage(ctx context.Context, m signal.Message) {
	// whatever is not left for an agent to pick up has been dealt with here
	defer func() {
		h.mu.Lock()
		for _, t := range h.tasks {
			if slices.Contains(t.Unread, m.Timestamp) {
				h.mu.Unlock()
				return
			}
		}
		h.mu.Unlock()
		h.read(ctx, []int64{m.Timestamp})
	}()
	if m.Quoted == 0 && statusWord.MatchString(strings.TrimSpace(m.Text)) {
		h.sendRaw(ctx, h.statusText())
		return
	}
	if m.Quoted == 0 && h.opts.Intake != nil && h.opts.Intake(ctx, m) {
		return
	}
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
			if t.expectsReply() && (target == nil || t.Updated.After(target.Updated)) {
				target = t
			}
		}
	}
	if cancelWord.MatchString(strings.TrimSpace(m.Text)) {
		if target == nil {
			// a task that is still investigating has sent nothing to quote
			for _, t := range h.tasks {
				if !active(t.State) {
					continue
				}
				if target != nil {
					target = nil
					break
				}
				target = t
			}
		}
		if target == nil {
			h.mu.Unlock()
			h.sendRaw(ctx, "🤖 I can't tell which task to cancel. Quote one of its messages, or use `"+h.cfg.App+" cancel <task>`.")
			return
		}
		name, title := target.Name, target.Title
		h.mu.Unlock()
		if err := h.Cancel(name); err == nil {
			h.sendRaw(ctx, fmt.Sprintf("🤖 **%s**\n\nCancelled.", title))
		}
		return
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
	defer h.kick()

	owner := h.cfg.OwnerName
	var note string
	switch {
	case proposal != nil && approval.MatchString(strings.TrimSpace(m.Text)):
		// run outside the lock: it calls out, e.g. to the Kubernetes API
		result, err := h.carryOut(ctx, proposal)
		if err != nil {
			slog.Error("approved action failed", "task", name, "action", proposal.Summary, "err", err)
			note = fmt.Sprintf("(automatic) %s approved your proposal (%s) but carrying it out failed: %v. The reply was: %q.", owner, proposal.Summary, err, m.Text)
		} else {
			slog.Info("ran approved action", "task", name, "action", proposal.Summary, "result", result)
			note = fmt.Sprintf("(automatic) %s approved your proposal and it was carried out: %s; %s. The reply was: %q. Verify that it fixed the problem, then report.", owner, proposal.Summary, result, m.Text)
		}
	case proposal != nil:
		note = fmt.Sprintf("%s did not approve your proposal (%s); nothing was changed. The reply was: %s", owner, proposal.Summary, m.Text)
	default:
		text := m.Text
		if text == "" {
			text = "(no text, only attachments)"
		}
		note = fmt.Sprintf("Reply from %s on Signal: %s", owner, text)
	}
	h.update(name, func(t *Task) {
		t.Inbox = append(t.Inbox, note+attach(t, m.Attachments, h.cfg.Prefix()))
		if m.Timestamp != 0 {
			t.Unread = append(t.Unread, m.Timestamp)
		}
	})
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
	text = strings.TrimSpace(text)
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

// Report sends text on the agent's behalf when it ended a turn without a
// message of its own, shortened to fit: the owner must always hear something.
func (h *Harness) Report(ctx context.Context, name, text string) error {
	if text = strings.TrimSpace(text); text == "" {
		text = "**What** The agent finished without a reply."
	}
	return h.TaskSend(ctx, name, truncate(text, h.cfg.MaxMessageChars))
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
	h.pickedUp(t)
	h.save(t)
	return msgs
}

// Progress is what the agent loop reports about a turn while it runs.
type Progress struct {
	Steps   int    `json:"steps"`   // tool calls
	Last    string `json:"last"`    // the latest one, in a few words
	Said    string `json:"said"`    // the agent's latest words to itself
	Tokens  int64  `json:"tokens"`  // read and written, over all its requests
	Written int64  `json:"written"` // of which written
	Repeats int    `json:"repeats"` // how often in a row it has made the same call
	Idle    int    `json:"idle"`    // seconds since the agent last did anything

	Started time.Time `json:"started"`
	At      time.Time `json:"at"`     // when this was reported
	Told    time.Time `json:"told"`   // when the owner last heard about the turn
	Warned  bool      `json:"warned"` // the owner was told it may be stuck
}

// stuckAfter is how many times in a row an agent makes the very same call
// before the owner is told. Polling something a few times is ordinary.
const stuckAfter = 8

func count(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%dk", n/1000)
	}
	return strconv.FormatInt(n, 10)
}

// summary is p for the owner: one line of numbers, then what the agent is at.
func (p *Progress) summary(now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s into this turn: %d steps, %s tokens (%s written).", age(now.Sub(p.Started)), p.Steps, count(p.Tokens), count(p.Written))
	if p.Last != "" {
		quiet := now.Sub(p.At) + time.Duration(p.Idle)*time.Second
		fmt.Fprintf(&b, "\nLatest, %s ago: `%s`", age(quiet), strings.ReplaceAll(p.Last, "`", "'"))
		if p.Repeats >= 3 {
			fmt.Fprintf(&b, " (%d times in a row)", p.Repeats)
		}
	}
	if p.Said != "" {
		fmt.Fprintf(&b, "\n“%s”", p.Said)
	}
	return b.String()
}

// Progress records what the agent loop reports about the running turn. From
// time to time it tells the owner, and once if the agent looks stuck.
func (h *Harness) Progress(ctx context.Context, name string, p Progress) {
	h.mu.Lock()
	t, ok := h.tasks[name]
	if !ok || t.Progress == nil {
		h.mu.Unlock()
		return
	}
	now := h.now()
	old := t.Progress
	p.Started, p.Told, p.Warned, p.At = old.Started, old.Told, old.Warned, now
	var tell string
	switch {
	case p.Repeats >= stuckAfter && !p.Warned:
		p.Warned, p.Told = true, now
		tell = "**Possibly stuck** It has made the same call " + strconv.Itoa(p.Repeats) + " times in a row. Reply `cancel` to stop it, or tell it what to do instead.\n" + p.summary(now)
	case h.cfg.ProgressEvery > 0 && now.Sub(p.Told) >= h.cfg.ProgressEvery && !t.Asked:
		p.Told = now
		tell = "**Progress** " + p.summary(now)
	}
	t.Progress = &p
	if p.Steps != old.Steps {
		// doing something is activity; reporting that nothing happens is not
		h.save(t)
	} else if err := h.store.PutTask(t.Name, t); err != nil {
		slog.Error("saving task", "task", t.Name, "err", err)
	}
	title := t.Title
	h.mu.Unlock()
	if tell == "" {
		return
	}
	// not TaskSend: this is not the agent's message, so the turn still owes one
	ts, err := h.msg.Send(ctx, fmt.Sprintf("🤖 **%s**\n\n%s", title, tell))
	if err != nil {
		slog.Error("signal send failed", "task", name, "err", err)
		return
	}
	h.mu.Lock()
	if t, ok := h.tasks[name]; ok {
		// quoting it reaches the task, like any of its messages
		t.Sent = append(t.Sent, ts)
		if err := h.store.PutTask(t.Name, t); err != nil {
			slog.Error("saving task", "task", t.Name, "err", err)
		}
	}
	h.mu.Unlock()
}

// TurnStart is called by the agent loop before each turn.
func (h *Harness) TurnStart(name string) {
	h.update(name, func(t *Task) {
		t.TurnSent = false
		now := h.now()
		t.Progress = &Progress{Started: now, At: now, Told: now}
		// the message that asked for the task; replies are marked by Inbox
		if len(t.Inbox) == 0 {
			h.pickedUp(t)
		}
	})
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

// RepoTarball returns the head commit of the task's branch of its repository,
// the default branch unless the task has another, and a tarball of it.
func (h *Harness) RepoTarball(ctx context.Context, name string) (string, io.ReadCloser, error) {
	h.mu.Lock()
	t, ok := h.tasks[name]
	var repo, ref string
	if ok {
		repo, ref = t.Repo, t.Ref
	}
	h.mu.Unlock()
	if !ok {
		return "", nil, fmt.Errorf("no task %s", name)
	}
	if repo == "" {
		return "", nil, &UserError{"this task has no repository; `repos` in agent.yaml is empty"}
	}
	return h.repo.Tarball(ctx, repo, ref)
}

// PullRequest opens or updates the task's pull request.
func (h *Harness) PullRequest(ctx context.Context, name string, pr *github.PullRequest) (string, error) {
	h.mu.Lock()
	t, ok := h.tasks[name]
	if !ok {
		h.mu.Unlock()
		return "", fmt.Errorf("no task %s", name)
	}
	k := h.agents[t.Role]
	if t.Repo == "" {
		h.mu.Unlock()
		return "", &UserError{"this task has no repository; `repos` in agent.yaml is empty"}
	}
	paths := k.PRPaths
	if len(t.PRPaths) > 0 {
		paths = t.PRPaths
	}
	if err := github.Validate(pr, paths); err != nil {
		h.mu.Unlock()
		return "", &UserError{err.Error()}
	}
	if t.PRCalls >= k.MaxPRCalls {
		h.mu.Unlock()
		return "", &UserError{"pull request limit for this task reached"}
	}
	t.PRCalls++
	h.save(t)
	repo := t.Repo
	footer := strings.TrimSpace(fmt.Sprintf("Opened by the %s while working on `%s` (task `%s`). %s", k.Name, t.Title, t.Name, k.PRNote))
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
		s := Summary{Name: t.Name, Title: t.Title, Repo: t.Repo, State: t.State, Created: t.Created,
			Updated: t.Updated, Asked: t.Asked, PR: t.PR, Messages: t.Messages}
		if t.Proposal != nil {
			s.Proposal = t.Proposal.Summary
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b Summary) int { return b.Created.Compare(a.Created) })
	return out
}

// Workspace returns the name of the workspace tasks start from, or "" while
// it is being prepared. With several agents it lists each one's.
func (h *Harness) Workspace() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	names := slices.Sorted(maps.Values(h.workspaces))
	return strings.Join(slices.Compact(names), ",")
}

// Say sends the owner a message that belongs to no task.
func (h *Harness) Say(ctx context.Context, text string) (int64, error) {
	return h.msg.Send(ctx, text)
}
