// Package kube provides the actions that change the cluster, carried out
// against the Kubernetes API with asre's own service account. Sandboxes never hold this credential.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/dr00tb/kubernetes-agents/internal/harness"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

var workloadKinds = map[string]string{
	"deployment":  "deployments",
	"statefulset": "statefulsets",
	"daemonset":   "daemonsets",
}

var dnsName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// Restart names a workload to restart.
type Restart struct {
	Namespace string `json:"namespace" jsonschema:"namespace of the workload"`
	Kind      string `json:"kind" jsonschema:"deployment, statefulset or daemonset"`
	Name      string `json:"name" jsonschema:"name of the workload"`
}

// validate normalises r and checks that it can be carried out.
func (r *Restart) validate(protected map[string]bool) error {
	r.Kind = strings.ToLower(r.Kind)
	if _, ok := workloadKinds[r.Kind]; !ok {
		return errors.New("kind must be deployment, statefulset or daemonset")
	}
	if !dnsName.MatchString(r.Namespace) || !dnsName.MatchString(r.Name) {
		return errors.New("invalid namespace or name")
	}
	if protected[r.Namespace] {
		return fmt.Errorf("namespace %s is protected; restarts there are not allowed", r.Namespace)
	}
	return nil
}

// RestartAction is the action "restart": a rolling restart of a workload
// outside the protected namespaces.
func (c *Client) RestartAction(protected map[string]bool) harness.Action {
	return harness.NewAction("restart",
		"Propose restarting a workload.",
		func(r *Restart) (string, error) {
			if err := r.validate(protected); err != nil {
				return "", err
			}
			return fmt.Sprintf("restart %s `%s/%s`", r.Kind, r.Namespace, r.Name), nil
		},
		c.restart)
}

// Client calls the Kubernetes API from inside the cluster.
type Client struct {
	API       string
	Namespace string // the pod's own
	http      *http.Client
	tokenFile string
	now       func() time.Time
	tokens    tokens
}

// InCluster returns a client authenticated with the pod's service account.
func InCluster(api string) (*Client, error) {
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	ns, _ := os.ReadFile(saDir + "/namespace")
	return &Client{API: api, Namespace: strings.TrimSpace(string(ns)), tokenFile: saDir + "/token", now: time.Now, http: &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
	}}, nil
}

// StatusError is a response from the API server that is not a success.
type StatusError struct {
	Method, Path string
	Code         int
	Body         string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Code, e.Body)
}

// NotFound reports whether err is the API server saying there is no such object.
func NotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == http.StatusNotFound
}

// call sends a request, with body as a strategic merge patch if there is one,
// and decodes the JSON reply into out.
func (c *Client) call(ctx context.Context, method, path string, body []byte, out any) error {
	contentType := ""
	if body != nil {
		contentType = "application/strategic-merge-patch+json"
	}
	return c.send(ctx, method, path, contentType, body, out)
}

// send sends a request and decodes the JSON reply into out, or copies it
// there if out is a *[]byte.
func (c *Client) send(ctx context.Context, method, path, contentType string, body []byte, out any) error {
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
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return &StatusError{Method: method, Path: path, Code: resp.StatusCode, Body: string(b)}
	}
	switch out := out.(type) {
	case nil:
		return nil
	case *[]byte:
		*out, err = io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		return err
	default:
		return json.NewDecoder(resp.Body).Decode(out)
	}
}

// restart is what `kubectl rollout restart` does: it stamps the pod template,
// and the workload's controller replaces the pods at the pace its update
// strategy sets, so a workload with several replicas stays up. ArgoCD does
// not count the stamp as drift.
func (c *Client) restart(ctx context.Context, a Restart) (string, error) {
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

// NewClient returns a client for the API server at api that reads its token
// from tokenFile on every call, for use outside a pod and in tests.
func NewClient(api, namespace, tokenFile string, hc *http.Client) *Client {
	return &Client{API: api, Namespace: namespace, tokenFile: tokenFile, now: time.Now, http: hc}
}
