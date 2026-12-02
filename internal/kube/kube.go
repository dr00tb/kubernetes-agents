// Package kube carries out approved actions against the Kubernetes API with
// the harness's own service account. Sandboxes never hold this credential.
package kube

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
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
	API  string
	http *http.Client
}

// InCluster returns a client authenticated with the pod's service account.
func InCluster(api string) (*Client, error) {
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	return &Client{API: api, http: &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
	}}, nil
}

func (c *Client) call(ctx context.Context, method, path string, out any) error {
	// the token is rotated on disk; read it every time
	token, err := os.ReadFile(saDir + "/token")
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.API+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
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

// Run carries out a validated action. A restart deletes the workload's pods so
// its controller recreates them; the object in Git stays untouched, so ArgoCD
// sees no drift.
func (c *Client) Run(ctx context.Context, a Action) (string, error) {
	var obj struct {
		Spec struct {
			Selector struct {
				MatchLabels map[string]string `json:"matchLabels"`
			} `json:"selector"`
		} `json:"spec"`
	}
	if err := c.call(ctx, http.MethodGet, fmt.Sprintf("/apis/apps/v1/namespaces/%s/%s/%s", a.Namespace, workloadKinds[a.Kind], a.Name), &obj); err != nil {
		return "", err
	}
	labels := obj.Spec.Selector.MatchLabels
	if len(labels) == 0 {
		return "", fmt.Errorf("the workload has no matchLabels selector")
	}
	var sel []string
	for k, v := range labels {
		sel = append(sel, k+"="+v)
	}
	sort.Strings(sel)
	var pods struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := c.call(ctx, http.MethodGet, fmt.Sprintf("/api/v1/namespaces/%s/pods?labelSelector=%s", a.Namespace, url.QueryEscape(strings.Join(sel, ","))), &pods); err != nil {
		return "", err
	}
	var names []string
	for _, p := range pods.Items {
		if err := c.call(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", a.Namespace, p.Metadata.Name), nil); err != nil {
			return "", err
		}
		names = append(names, p.Metadata.Name)
	}
	if len(names) == 0 {
		return "deleted 0 pods", nil
	}
	return fmt.Sprintf("deleted %d pod(s): %s", len(names), strings.Join(names, ", ")), nil
}
