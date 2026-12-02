package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Kind is a type of task: the sandbox it runs in, what it may reach, and how
// it is started. Each kind is a directory under CONFIG_DIR holding:
//
//	kind.yaml       this struct
//	workspace.yaml  the AX Workspace, with placeholders WORKSPACE_NAME,
//	                AXH_URL and AXH_VERSION
//	*.yaml          any other file is an AX Gateway, applied as is
type Kind struct {
	Name string `yaml:"-"`
	// Gateway is the AX Gateway the kind's tasks use.
	Gateway string `yaml:"gateway"`
	// Agent names the agent in pull request footers, e.g. "on-call agent".
	Agent string `yaml:"agent"`
	// BranchPrefix is prepended to the task name for pull request branches.
	BranchPrefix string `yaml:"branchPrefix"`
	// Command is the task's command; it runs on every start of the sandbox.
	Command []string `yaml:"command"`
	// Env is added to every task of this kind. It must not hold secrets:
	// credentials are injected by the Gateway.
	Env map[string]string `yaml:"env"`
	// Repos are the repositories (owner/name) the kind's tasks may work on;
	// the first is the default. Empty means GITHUB_REPO.
	Repos []string `yaml:"repos"`
	// PRPaths limits pull requests to these path prefixes. Unset means
	// PR_PATH_PREFIXES; an empty list allows any path outside .github/.
	PRPaths []string `yaml:"prPaths"`
	// PRNote is appended to the footer of every pull request, e.g. what merging does.
	PRNote string `yaml:"prNote"`

	workspaceTemplate string
	gateways          [][]byte
}

// LoadKinds reads every kind under dir.
func LoadKinds(dir string) (map[string]*Kind, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	kinds := map[string]*Kind{}
	for _, e := range entries {
		// ConfigMap mounts add dot-prefixed bookkeeping entries
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		k, err := loadKind(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("kind %s: %w", e.Name(), err)
		}
		k.Name = e.Name()
		kinds[k.Name] = k
	}
	if len(kinds) == 0 {
		return nil, fmt.Errorf("no task kinds in %s", dir)
	}
	return kinds, nil
}

func loadKind(dir string) (*Kind, error) {
	data, err := os.ReadFile(filepath.Join(dir, "kind.yaml"))
	if err != nil {
		return nil, err
	}
	k := &Kind{}
	if err := yaml.Unmarshal(data, k); err != nil {
		return nil, err
	}
	if k.Gateway == "" || len(k.Command) == 0 {
		return nil, fmt.Errorf("kind.yaml needs gateway and command")
	}
	if k.Agent == "" {
		k.Agent = filepath.Base(dir) + " agent"
	}
	ws, err := os.ReadFile(filepath.Join(dir, "workspace.yaml"))
	if err != nil {
		return nil, err
	}
	k.workspaceTemplate = string(ws)
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	for _, f := range files {
		switch filepath.Base(f) {
		case "kind.yaml", "workspace.yaml":
			continue
		}
		gw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		k.gateways = append(k.gateways, gw)
	}
	return k, nil
}

// workspace renders the workspace manifest. A Workspace is immutable, so its
// name carries a hash of its content: any change, including a new axh version
// when the workspace downloads axh, creates a new one.
func (k *Kind) workspace(selfURL, version string) (name string, manifest []byte) {
	spec := strings.NewReplacer("AXH_URL", selfURL, "AXH_VERSION", version).Replace(k.workspaceTemplate)
	sum := sha256.Sum256([]byte(spec))
	name = k.Name + "-" + hex.EncodeToString(sum[:])[:10]
	return name, []byte(strings.ReplaceAll(spec, "WORKSPACE_NAME", name))
}
