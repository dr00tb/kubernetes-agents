package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dr00tb/kubernetes-agents/internal/config"
	"gopkg.in/yaml.v3"
)

// Agent is how an agent is run: the sandbox a task starts from, what it may
// reach, and the repositories it may change. It is read from a directory:
//
//	agent.yaml      this struct
//	workspace.yaml  the AX Workspace, with placeholders WORKSPACE_NAME and,
//	                for the application asre, ASRE_URL and ASRE_VERSION
//	*.yaml          any other file is an AX Gateway, applied as is
type Agent struct {
	// Name names the agent in pull request footers, e.g. "on-call agent".
	Name string `yaml:"name"`
	// Gateway is the AX Gateway tasks use.
	Gateway string `yaml:"gateway"`
	// Command is a task's command; it runs on every start of the sandbox.
	Command []string `yaml:"command"`
	// Env is added to every task. It must not hold secrets: credentials are
	// injected by the Gateway.
	Env map[string]string `yaml:"env"`
	// Repos are the repositories (owner/name) tasks may work on; the first is
	// the default. Without any, tasks cannot fetch a repository or open pull
	// requests.
	Repos []string `yaml:"repos"`
	// BranchPrefix is prepended to the task name for pull request branches.
	BranchPrefix string `yaml:"branchPrefix"`
	// PRPaths limits pull requests to these path prefixes. Empty allows any
	// path outside .github/.
	PRPaths []string `yaml:"prPaths"`
	// PRNote is appended to the footer of every pull request, e.g. what merging does.
	PRNote string `yaml:"prNote"`
	// MaxPRCalls is how often one task may open or update its pull request. Default 5.
	MaxPRCalls int `yaml:"maxPRCalls"`
	// Doing says what a running task is doing, for the owner's status list. Default "investigating".
	Doing string `yaml:"doing"`

	workspaceTemplate string
	gateways          [][]byte
}

// LoadAgent reads the agent's configuration from dir.
func LoadAgent(dir string) (*Agent, error) {
	data, err := os.ReadFile(filepath.Join(dir, "agent.yaml"))
	if err != nil {
		return nil, err
	}
	a := &Agent{}
	if err := yaml.Unmarshal(data, a); err != nil {
		return nil, err
	}
	if a.Gateway == "" || len(a.Command) == 0 {
		return nil, errors.New("agent.yaml needs gateway and command")
	}
	if a.Name == "" {
		a.Name = "SRE agent"
	}
	if a.MaxPRCalls == 0 {
		a.MaxPRCalls = 5
	}
	if a.Doing == "" {
		a.Doing = "investigating"
	}
	ws, err := os.ReadFile(filepath.Join(dir, "workspace.yaml"))
	if err != nil {
		return nil, err
	}
	a.workspaceTemplate = string(ws)
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	for _, f := range files {
		switch filepath.Base(f) {
		case "agent.yaml", "workspace.yaml":
			continue
		}
		gw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		a.gateways = append(a.gateways, gw)
	}
	return a, nil
}

// LoadAgents reads the agents an application runs, by role. A directory
// holding agent.yaml is one agent with the role ""; otherwise every
// subdirectory holding one is an agent, with the subdirectory's name as its role.
func LoadAgents(dir string) (map[string]*Agent, error) {
	if _, err := os.Stat(filepath.Join(dir, "agent.yaml")); err == nil {
		a, err := LoadAgent(dir)
		if err != nil {
			return nil, err
		}
		return map[string]*Agent{"": a}, nil
	}
	found, err := filepath.Glob(filepath.Join(dir, "*", "agent.yaml"))
	if err != nil {
		return nil, err
	}
	agents := map[string]*Agent{}
	for _, f := range found {
		sub := filepath.Dir(f)
		// a mounted ConfigMap keeps its files in hidden directories
		if strings.HasPrefix(filepath.Base(sub), ".") {
			continue
		}
		a, err := LoadAgent(sub)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(sub), err)
		}
		agents[filepath.Base(sub)] = a
	}
	if len(agents) == 0 {
		return nil, fmt.Errorf("no agent.yaml in %s or its subdirectories", dir)
	}
	return agents, nil
}

// workspace renders the workspace manifest. A Workspace is immutable, so its
// name carries a hash of its content: any change, including a new version of
// the application when the workspace downloads its binary, creates a new one.
func (a *Agent) workspace(cfg *config.Config) (name string, manifest []byte) {
	p := cfg.Prefix()
	spec := strings.NewReplacer(p+"URL", cfg.SelfURL, p+"VERSION", cfg.Version).Replace(a.workspaceTemplate)
	sum := sha256.Sum256([]byte(spec))
	name = cfg.App + "-" + hex.EncodeToString(sum[:])[:10]
	return name, []byte(strings.ReplaceAll(spec, "WORKSPACE_NAME", name))
}
