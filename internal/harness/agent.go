package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Agent is how asre runs its agent: the sandbox a task starts from, what it
// may reach, and the repositories it may change. It is read from CONFIG_DIR:
//
//	agent.yaml      this struct
//	workspace.yaml  the AX Workspace, with placeholders WORKSPACE_NAME,
//	                ASRE_URL and ASRE_VERSION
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

// ownWorkspace matches the names workspace gives, so cleanup touches no other.
var ownWorkspace = regexp.MustCompile(`^asre-[0-9a-f]{10}$`)

// workspace renders the workspace manifest. A Workspace is immutable, so its
// name carries a hash of its content: any change, including a new asre version
// when the workspace downloads asre, creates a new one.
func (a *Agent) workspace(selfURL, version string) (name string, manifest []byte) {
	spec := strings.NewReplacer("ASRE_URL", selfURL, "ASRE_VERSION", version).Replace(a.workspaceTemplate)
	sum := sha256.Sum256([]byte(spec))
	name = "asre-" + hex.EncodeToString(sum[:])[:10]
	return name, []byte(strings.ReplaceAll(spec, "WORKSPACE_NAME", name))
}
