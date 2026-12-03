// Package kube carries out approved actions against the Kubernetes API with
// asre's own service account. Sandboxes never hold this credential.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

var workloadKinds = map[string]string{
	"deployment":  "deployments",
	"statefulset": "statefulsets",
	"daemonset":   "daemonsets",
}

var dnsName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// Action is something an agent proposes and the owner approves.
type Action struct {
	Type      string `json:"action"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func (a Action) String() string {
	return fmt.Sprintf("%s %s %s/%s", a.Type, a.Kind, a.Namespace, a.Name)
}

// Validate normalises a and checks that it can be carried out.
func (a *Action) Validate(protected map[string]bool) error {
	a.Kind = strings.ToLower(a.Kind)
	if a.Type != "restart" {
		return fmt.Errorf("only the action 'restart' is supported")
	}
	if _, ok := workloadKinds[a.Kind]; !ok {
		return fmt.Errorf("kind must be deployment, statefulset or daemonset")
	}
	if !dnsName.MatchString(a.Namespace) || !dnsName.MatchString(a.Name) {
		return fmt.Errorf("invalid namespace or name")
	}
	if protected[a.Namespace] {
		return fmt.Errorf("namespace %s is protected; restarts there are not allowed", a.Namespace)
	}
	return nil
}

// Client calls the Kubernetes API from inside the cluster.
type Client struct {
	API       string
	http      *http.Client
	tokenFile string
	now       func() time.Time
}

// InCluster returns a client authenticated with the pod's service account.
func InCluster(api string) (*Client, error) {
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	return &Client{API: api, tokenFile: saDir + "/token", now: time.Now, http: &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
	}}, nil
}

// call sends a request, with body as a strategic merge patch if there is one,
// and decodes the JSON reply into out.
func (c *Client) call(ctx context.Context, method, path string, body []byte, out any) error {
	// the token is rotated on disk; read it every time
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.API+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if body != nil {
		req.Header.Set("Content-Type", "application/strategic-merge-patch+json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, b)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Run carries out a validated action. A restart is what `kubectl rollout
// restart` does: it stamps the pod template, and the workload's controller
// replaces the pods at the pace its update strategy sets, so a workload with
// several replicas stays up. ArgoCD does not count the stamp as drift.
func (c *Client) Run(ctx context.Context, a Action) (string, error) {
	path := fmt.Sprintf("/apis/apps/v1/namespaces/%s/%s/%s", a.Namespace, workloadKinds[a.Kind], a.Name)
	var obj struct {
		Spec struct {
			UpdateStrategy struct {
				Type string `json:"type"`
			} `json:"updateStrategy"`
		} `json:"spec"`
	}
	if err := c.call(ctx, http.MethodGet, path, nil, &obj); err != nil {
		return "", err
	}
	// with OnDelete the controller replaces a pod only once someone deletes it
	if obj.Spec.UpdateStrategy.Type == "OnDelete" {
		return "", fmt.Errorf("%s %s/%s has the update strategy OnDelete, so a restart would change nothing until its pods are deleted by hand", a.Kind, a.Namespace, a.Name)
	}
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{"kubectl.kubernetes.io/restartedAt": c.now().UTC().Format(time.RFC3339)},
	}}}})
	if err := c.call(ctx, http.MethodPatch, path, patch, nil); err != nil {
		return "", err
	}
	return fmt.Sprintf("a rolling restart has started; follow it with `kubectl -n %s rollout status %s/%s`", a.Namespace, a.Kind, a.Name), nil
}
