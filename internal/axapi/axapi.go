// Package axapi applies AX resources and drives task lifecycles through the
// AX gRPC API.
package axapi

import (
	"context"
	"fmt"
	"strings"
	"time"

	axclient "github.com/google/ax/client"
	ax "github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
)

// lifecycleTimeout bounds calls that wait for a sandbox: creating a workspace
// builds and pre-warms its snapshot, which takes minutes.
const lifecycleTimeout = 15 * time.Minute

// TaskSpec is what the harness needs to start a task.
type TaskSpec struct {
	Name      string
	Workspace string
	Gateway   string
	Goal      string
	Command   []string
	Env       map[string]string
	Labels    map[string]string
	Debug     bool
}

// Sandbox is the part of AX the harness uses.
type Sandbox interface {
	ApplyGateway(ctx context.Context, manifest []byte) error
	// ApplyWorkspace creates the workspace unless it exists, and returns once it is ready.
	ApplyWorkspace(ctx context.Context, manifest []byte) error
	// CreateTask creates a task; one that already exists is not an error.
	CreateTask(ctx context.Context, spec TaskSpec) error
	ResumeTask(ctx context.Context, name string) error
	SuspendTask(ctx context.Context, name string) error
	// DeleteTask deletes a task; one that does not exist is not an error.
	DeleteTask(ctx context.Context, name string) error
	// Tasks lists the tasks in the atespace.
	Tasks(ctx context.Context) ([]TaskInfo, error)
	// Workspaces lists the names of the workspaces in the atespace.
	Workspaces(ctx context.Context) ([]string, error)
	// DeleteWorkspace deletes a workspace; one that does not exist is not an error.
	DeleteWorkspace(ctx context.Context, name string) error
}

// Task states as AX reports them, without the TASK_STATE_ prefix.
const (
	StateRunning   = "RUNNING"
	StateSuspended = "SUSPENDED"
	StateCrashed   = "CRASHED"
)

// TaskInfo is a task as AX sees it.
type TaskInfo struct {
	Name   string
	State  string // RESUMING, RUNNING, SUSPENDING, SUSPENDED, CRASHED, ...
	Labels map[string]string
}

// Client implements Sandbox against an ax-server.
type Client struct {
	ax       ax.AXClient
	conn     *grpc.ClientConn
	atespace string
}

// Dial connects to the ax-server at serverURL ("http://host:port").
func Dial(ctx context.Context, serverURL, atespace string) (*Client, error) {
	c, conn, err := axclient.Dial(ctx, axclient.Options{ServerURL: serverURL})
	if err != nil {
		return nil, err
	}
	return &Client{ax: c, conn: conn, atespace: atespace}, nil
}

func (c *Client) Close() error { return c.conn.Close() }

func (c *Client) meta(m **ax.ObjectMeta) error {
	if *m == nil {
		*m = &ax.ObjectMeta{}
	}
	if (*m).Atespace == "" {
		(*m).Atespace = c.atespace
	}
	if (*m).Atespace != c.atespace {
		return fmt.Errorf("manifest is for atespace %q, axh manages %q", (*m).Atespace, c.atespace)
	}
	return nil
}

func (c *Client) ApplyGateway(ctx context.Context, manifest []byte) error {
	var gw ax.Gateway
	if err := yaml.Unmarshal(manifest, &gw); err != nil {
		return fmt.Errorf("parsing gateway: %w", err)
	}
	if err := c.meta(&gw.Metadata); err != nil {
		return err
	}
	existing, err := c.ax.GetGateway(ctx, &ax.GetGatewayRequest{Atespace: gw.Metadata.Atespace, Name: gw.Metadata.Name})
	switch {
	case status.Code(err) == codes.NotFound:
		_, err = c.ax.CreateGateway(ctx, &ax.CreateGatewayRequest{Gateway: &gw})
	case err != nil:
		return err
	case proto.Equal(existing.GetSpec(), gw.GetSpec()):
		return nil
	default:
		_, err = c.ax.UpdateGateway(ctx, &ax.UpdateGatewayRequest{Gateway: &gw})
	}
	if err != nil {
		return fmt.Errorf("gateway %s: %w", gw.Metadata.Name, err)
	}
	return nil
}

func (c *Client) ApplyWorkspace(ctx context.Context, manifest []byte) error {
	var ws ax.Workspace
	if err := yaml.Unmarshal(manifest, &ws); err != nil {
		return fmt.Errorf("parsing workspace: %w", err)
	}
	if err := c.meta(&ws.Metadata); err != nil {
		return err
	}
	existing, err := c.ax.GetWorkspace(ctx, &ax.GetWorkspaceRequest{Atespace: ws.Metadata.Atespace, Name: ws.Metadata.Name})
	if err == nil && existing.GetStatus().GetPhase() == ax.WorkspacePhaseReady {
		return nil
	}
	if err != nil && status.Code(err) != codes.NotFound {
		return err
	}
	// CreateWorkspace returns once the snapshot is ready, also for one that is
	// still being prepared from an earlier call.
	ctx, cancel := context.WithTimeout(ctx, lifecycleTimeout)
	defer cancel()
	if _, err := c.ax.CreateWorkspace(ctx, &ax.CreateWorkspaceRequest{Workspace: &ws}); err != nil {
		return fmt.Errorf("workspace %s: %w", ws.Metadata.Name, err)
	}
	return nil
}

func (c *Client) CreateTask(ctx context.Context, s TaskSpec) error {
	env := make([]*ax.EnvVar, 0, len(s.Env))
	for k, v := range s.Env {
		env = append(env, &ax.EnvVar{Name: k, Value: v})
	}
	task := &ax.Task{
		ApiVersion: "ax.io/v1alpha1",
		Kind:       ax.KindTask,
		Metadata:   &ax.ObjectMeta{Name: s.Name, Atespace: c.atespace, Labels: s.Labels},
		Spec: &ax.TaskSpec{
			Debug:     s.Debug,
			Workspace: &ax.WorkspaceRef{Name: s.Workspace},
			Gateway:   &ax.GatewayRef{Name: s.Gateway},
			Goal:      &ax.Goal{Text: s.Goal},
			Env:       env,
			Commands:  s.Command,
		},
	}
	ctx, cancel := context.WithTimeout(ctx, lifecycleTimeout)
	defer cancel()
	_, err := c.ax.CreateTask(ctx, &ax.CreateTaskRequest{Task: task})
	if status.Code(err) == codes.AlreadyExists {
		return nil
	}
	return err
}

func (c *Client) ResumeTask(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, lifecycleTimeout)
	defer cancel()
	_, err := c.ax.ResumeTask(ctx, &ax.ResumeTaskRequest{Atespace: c.atespace, Name: name})
	return err
}

func (c *Client) SuspendTask(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, lifecycleTimeout)
	defer cancel()
	_, err := c.ax.SuspendTask(ctx, &ax.SuspendTaskRequest{Atespace: c.atespace, Name: name})
	return err
}

func (c *Client) Tasks(ctx context.Context) ([]TaskInfo, error) {
	var out []TaskInfo
	token := ""
	for {
		res, err := c.ax.ListTasks(ctx, &ax.ListTasksRequest{Atespace: c.atespace, PageToken: token})
		if err != nil {
			return nil, err
		}
		for _, t := range res.GetTasks() {
			out = append(out, TaskInfo{
				Name:   t.GetMetadata().GetName(),
				State:  strings.TrimPrefix(t.GetStatus().GetState().String(), "TASK_STATE_"),
				Labels: t.GetMetadata().GetLabels(),
			})
		}
		if token = res.GetNextPageToken(); token == "" {
			return out, nil
		}
	}
}

func (c *Client) Workspaces(ctx context.Context) ([]string, error) {
	var out []string
	token := ""
	for {
		res, err := c.ax.ListWorkspaces(ctx, &ax.ListWorkspacesRequest{Atespace: c.atespace, PageToken: token})
		if err != nil {
			return nil, err
		}
		for _, w := range res.GetWorkspaces() {
			out = append(out, w.GetMetadata().GetName())
		}
		if token = res.GetNextPageToken(); token == "" {
			return out, nil
		}
	}
}

func (c *Client) DeleteWorkspace(ctx context.Context, name string) error {
	_, err := c.ax.DeleteWorkspace(ctx, &ax.DeleteWorkspaceRequest{Atespace: c.atespace, Name: name})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}

func (c *Client) DeleteTask(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, lifecycleTimeout)
	defer cancel()
	_, err := c.ax.DeleteTask(ctx, &ax.DeleteTaskRequest{Atespace: c.atespace, Name: name})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}
