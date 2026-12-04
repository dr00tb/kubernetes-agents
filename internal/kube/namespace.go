package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// plurals are the resource names of the kinds whose plural is not the
// lower-case kind with an s.
var plurals = map[string]string{
	"NetworkPolicy": "networkpolicies",
	"Ingress":       "ingresses",
}

// Apply applies the objects in manifest, YAML documents separated by ---,
// with server-side apply, as the field manager owner. Every object is put in
// namespace, whatever the manifest says; a Namespace object must be that
// namespace. Applying the same manifest again changes nothing.
func (c *Client) Apply(ctx context.Context, owner, namespace string, manifest []byte) error {
	if !dnsName.MatchString(namespace) {
		return fmt.Errorf("invalid namespace %q", namespace)
	}
	dec := yaml.NewDecoder(bytes.NewReader(manifest))
	for {
		var obj map[string]any
		err := dec.Decode(&obj)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("parsing manifest: %w", err)
		}
		if len(obj) == 0 {
			continue
		}
		apiVersion, _ := obj["apiVersion"].(string)
		kind, _ := obj["kind"].(string)
		meta, _ := obj["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		if apiVersion == "" || kind == "" || !dnsName.MatchString(name) {
			return fmt.Errorf("manifest object needs apiVersion, kind and a valid metadata.name (got %s %q)", kind, name)
		}
		root := "/apis/" + apiVersion
		if !strings.Contains(apiVersion, "/") {
			root = "/api/" + apiVersion
		}
		var path string
		if kind == "Namespace" {
			if name != namespace {
				return fmt.Errorf("the manifest's Namespace is %q, not %q", name, namespace)
			}
			path = root + "/namespaces/" + name
		} else {
			meta["namespace"] = namespace
			plural, ok := plurals[kind]
			if !ok {
				plural = strings.ToLower(kind) + "s"
			}
			path = fmt.Sprintf("%s/namespaces/%s/%s/%s", root, namespace, plural, name)
		}
		body, err := json.Marshal(obj)
		if err != nil {
			return err
		}
		q := url.Values{"fieldManager": {owner}, "force": {"true"}}
		if err := c.send(ctx, http.MethodPatch, path+"?"+q.Encode(), "application/apply-patch+yaml", body, nil); err != nil {
			return fmt.Errorf("applying %s %s: %w", kind, name, err)
		}
	}
}

// DeleteNamespace deletes a namespace and everything in it. One that does not
// exist is not an error.
func (c *Client) DeleteNamespace(ctx context.Context, name string) error {
	if !dnsName.MatchString(name) {
		return fmt.Errorf("invalid namespace %q", name)
	}
	err := c.call(ctx, http.MethodDelete, "/api/v1/namespaces/"+name, nil, nil)
	if NotFound(err) {
		return nil
	}
	return err
}

// tokens caches the service account tokens Proxy uses.
type tokens struct {
	mu     sync.Mutex
	byName map[string]token
}

type token struct {
	value   string
	expires time.Time
}

// Token returns a token for a service account, valid for at least ten more
// minutes. The client's own service account must be allowed to create
// serviceaccounts/token there.
func (c *Client) Token(ctx context.Context, namespace, serviceAccount string) (string, error) {
	key := namespace + "/" + serviceAccount
	c.tokens.mu.Lock()
	defer c.tokens.mu.Unlock()
	if t, ok := c.tokens.byName[key]; ok && c.now().Add(10*time.Minute).Before(t.expires) {
		return t.value, nil
	}
	var res struct {
		Status struct {
			Token      string    `json:"token"`
			Expiration time.Time `json:"expirationTimestamp"`
		} `json:"status"`
	}
	body := []byte(`{"apiVersion":"authentication.k8s.io/v1","kind":"TokenRequest","spec":{"expirationSeconds":3600}}`)
	path := fmt.Sprintf("/api/v1/namespaces/%s/serviceaccounts/%s/token", namespace, serviceAccount)
	if err := c.send(ctx, http.MethodPost, path, "application/json", body, &res); err != nil {
		return "", err
	}
	if c.tokens.byName == nil {
		c.tokens.byName = map[string]token{}
	}
	c.tokens.byName[key] = token{res.Status.Token, res.Status.Expiration}
	return res.Status.Token, nil
}

// Proxy forwards r to the API server as a service account, with the path
// given: what the caller may do there is what that account may do. It
// streams, so watches, logs -f and exec work through it.
func (c *Client) Proxy(w http.ResponseWriter, r *http.Request, namespace, serviceAccount, path string) {
	tok, err := c.Token(r.Context(), namespace, serviceAccount)
	if err != nil {
		http.Error(w, "no credentials for the namespace: "+err.Error(), http.StatusBadGateway)
		return
	}
	target, err := url.Parse(c.API)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	proxy := &httputil.ReverseProxy{
		Transport:     c.http.Transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = target.Scheme, target.Host
			pr.Out.URL.Path, pr.Out.URL.RawPath = path, ""
			pr.Out.Host = target.Host
			pr.Out.Header.Set("Authorization", "Bearer "+tok)
			// what the caller says about who it is must not reach the API server
			for h := range pr.Out.Header {
				if strings.HasPrefix(h, "Impersonate-") {
					pr.Out.Header.Del(h)
				}
			}
		},
	}
	proxy.ServeHTTP(w, r)
}

// Build is an image to build from a build context.
type Build struct {
	Name       string // of the Job
	Image      string // the reference to push, with its tag
	ContextURL string // a gzipped tarball of the build context, fetched by the Job
	Builder    string // BuildKit image, e.g. moby/buildkit:rootless
	Secret     string // dockerconfigjson Secret with the registry's credentials
	Labels     map[string]string
}

// StartBuild creates a Job in the client's own namespace that builds b with
// rootless BuildKit and pushes it.
func (c *Client) StartBuild(ctx context.Context, b Build) error {
	script := `set -eu
mkdir -p /work/src /home/user/.docker
wget -q -O /work/context.tgz "$CONTEXT_URL"
tar -xzf /work/context.tgz -C /work/src
cp /docker-config/.dockerconfigjson /home/user/.docker/config.json
buildctl-daemonless.sh build --frontend dockerfile.v0 \
  --local context=/work/src --local dockerfile=/work/src \
  --output "type=image,name=$IMAGE,push=true"
echo "pushed $IMAGE"`
	job := map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   map[string]any{"name": b.Name, "labels": b.Labels},
		"spec": map[string]any{
			"backoffLimit":            0,
			"activeDeadlineSeconds":   1800,
			"ttlSecondsAfterFinished": 3600,
			"template": map[string]any{
				"metadata": map[string]any{
					"labels":      b.Labels,
					"annotations": map[string]string{"container.apparmor.security.beta.kubernetes.io/build": "unconfined"},
				},
				"spec": map[string]any{
					"restartPolicy":                "Never",
					"automountServiceAccountToken": false,
					"containers": []map[string]any{{
						"name":    "build",
						"image":   b.Builder,
						"command": []string{"sh", "-c", script},
						"env": []map[string]string{
							{"name": "CONTEXT_URL", "value": b.ContextURL},
							{"name": "IMAGE", "value": b.Image},
							{"name": "BUILDKITD_FLAGS", "value": "--oci-worker-no-process-sandbox"},
						},
						"securityContext": map[string]any{
							"runAsUser": 1000, "runAsGroup": 1000,
							"seccompProfile": map[string]string{"type": "Unconfined"},
						},
						"resources": map[string]any{
							"requests": map[string]string{"cpu": "100m", "memory": "256Mi"},
							"limits":   map[string]string{"memory": "4Gi"},
						},
						"volumeMounts": []map[string]any{
							{"name": "work", "mountPath": "/work"},
							{"name": "docker-config", "mountPath": "/docker-config", "readOnly": true},
						},
					}},
					"volumes": []map[string]any{
						{"name": "work", "emptyDir": map[string]any{}},
						{"name": "docker-config", "secret": map[string]any{"secretName": b.Secret}},
					},
				},
			},
		},
	}
	body, err := json.Marshal(job)
	if err != nil {
		return err
	}
	return c.send(ctx, http.MethodPost, "/apis/batch/v1/namespaces/"+c.Namespace+"/jobs", "application/json", body, nil)
}

// stuck are the reasons a container waits for that do not pass on their own.
var stuck = map[string]bool{
	"ImagePullBackOff": true, "ErrImagePull": true, "InvalidImageName": true,
	"CreateContainerConfigError": true, "CreateContainerError": true,
}

// BuildStatus reports whether the build Job of that name has finished and
// succeeded, and the end of its log. A build whose pod cannot start counts
// as failed, with the reason as its log: the Job itself would only say so
// when its deadline passes.
func (c *Client) BuildStatus(ctx context.Context, name string) (done, ok bool, log string, err error) {
	var job struct {
		Status struct {
			Succeeded int `json:"succeeded"`
			Failed    int `json:"failed"`
		} `json:"status"`
	}
	if err := c.send(ctx, http.MethodGet, "/apis/batch/v1/namespaces/"+c.Namespace+"/jobs/"+name, "", nil, &job); err != nil {
		return false, false, "", err
	}
	done, ok = job.Status.Succeeded+job.Status.Failed > 0, job.Status.Succeeded > 0
	var pods struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				ContainerStatuses []struct {
					State struct {
						Waiting *struct {
							Reason  string `json:"reason"`
							Message string `json:"message"`
						} `json:"waiting"`
					} `json:"state"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	sel := url.QueryEscape("job-name=" + name)
	if err := c.send(ctx, http.MethodGet, "/api/v1/namespaces/"+c.Namespace+"/pods?labelSelector="+sel, "", nil, &pods); err != nil || len(pods.Items) == 0 {
		return done, ok, "", nil
	}
	for _, cs := range pods.Items[0].Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && stuck[w.Reason] && !done {
			return true, false, fmt.Sprintf("the build could not start (%s): %s. This is a problem with the build setup, not with your Dockerfile.", w.Reason, w.Message), nil
		}
	}
	var raw []byte
	// the log is a convenience: a pod that has not started yet has none
	_ = c.send(ctx, http.MethodGet, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/log?tailLines=60", c.Namespace, pods.Items[0].Metadata.Name), "", nil, &raw)
	return done, ok, string(bytes.ToValidUTF8(raw, nil)), nil
}
