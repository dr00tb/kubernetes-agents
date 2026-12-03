// Package github opens pull requests through the GitHub REST API on behalf of
// a task. The token stays in this process: whatever holds it could push to the
// default branch, so sandboxes only ever send file contents here.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxFiles = 20
	MaxBytes = 1 << 20
)

// Error is a GitHub API error, or a conflict found before calling it.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("GitHub %d: %s", e.Status, e.Message) }

// Client is a GitHub API client.
type Client struct {
	API   string // https://api.github.com
	Token string
	HTTP  *http.Client
}

func (c *Client) Enabled() bool { return c.Token != "" }

func (c *Client) do(ctx context.Context, method, p string, body any, accept string) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.API+p, r)
	if err != nil {
		return nil, err
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "asre")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		var e struct {
			Message string `json:"message"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&e)
		if e.Message == "" {
			e.Message = resp.Status
		}
		return nil, &Error{Status: resp.StatusCode, Message: e.Message}
	}
	return resp, nil
}

func (c *Client) json(ctx context.Context, method, p string, body, out any) error {
	resp, err := c.do(ctx, method, p, body, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// defaultBranch returns the name of repo's default branch.
func (c *Client) defaultBranch(ctx context.Context, repo string) (string, error) {
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.json(ctx, http.MethodGet, repo, nil, &r); err != nil {
		return "", err
	}
	if r.DefaultBranch == "" {
		return "", errors.New("the repository has no default branch")
	}
	return r.DefaultBranch, nil
}

// Tarball returns the commit SHA at the head of the default branch of repo
// (owner/name) and a gzipped tarball of it. The caller closes the reader.
func (c *Client) Tarball(ctx context.Context, repoName string) (string, io.ReadCloser, error) {
	repo := "/repos/" + repoName
	base, err := c.defaultBranch(ctx, repo)
	if err != nil {
		return "", nil, err
	}
	resp, err := c.do(ctx, http.MethodGet, repo+"/commits/"+url.PathEscape(base), nil, "application/vnd.github.sha")
	if err != nil {
		return "", nil, err
	}
	sha, err := io.ReadAll(io.LimitReader(resp.Body, 100))
	resp.Body.Close()
	if err != nil {
		return "", nil, err
	}
	s := strings.TrimSpace(string(sha))
	resp, err = c.do(ctx, http.MethodGet, repo+"/tarball/"+s, nil, "")
	if err != nil {
		return "", nil, err
	}
	return s, resp.Body, nil
}

// PullRequest is a change proposed by an agent: the full new content of each
// file, or nil to delete it, on top of the commit BaseSHA it started from.
type PullRequest struct {
	Title   string             `json:"title"`
	Body    string             `json:"body"`
	BaseSHA string             `json:"base_sha"`
	Files   map[string]*string `json:"files"`
}

var sha40 = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Validate checks pr against the limits and the allowed path prefixes. With no
// prefixes, any path outside .github/ is allowed: workflows run with the
// repository's secrets.
func Validate(pr *PullRequest, prefixes []string) error {
	pr.Title = strings.TrimSpace(pr.Title)
	pr.Body = strings.TrimSpace(pr.Body)
	if pr.Title == "" || utf8.RuneCountInString(pr.Title) > 100 {
		return errors.New("title is required and at most 100 characters")
	}
	if !sha40.MatchString(pr.BaseSHA) {
		return errors.New("base_sha must be the commit `asre agent repo` fetched")
	}
	if len(pr.Files) == 0 {
		return errors.New("files must map at least one path to its new content (null deletes it)")
	}
	if len(pr.Files) > MaxFiles {
		return fmt.Errorf("at most %d files per pull request", MaxFiles)
	}
	total := 0
	for p, content := range pr.Files {
		if path.Clean(p) != p || strings.HasPrefix(p, "/") || p == ".." || strings.HasPrefix(p, "../") {
			return fmt.Errorf("%s: not a clean relative path", p)
		}
		if len(prefixes) > 0 && !slices.ContainsFunc(prefixes, func(pre string) bool { return strings.HasPrefix(p, pre) }) {
			return fmt.Errorf("%s: only files under %s can be changed", p, strings.Join(prefixes, ", "))
		}
		if len(prefixes) == 0 && strings.HasPrefix(p, ".github/") {
			return fmt.Errorf("%s: files under .github/ cannot be changed", p)
		}
		if content != nil {
			total += len(*content)
		}
	}
	if total > MaxBytes {
		return fmt.Errorf("the change is %d bytes; the limit is %d", total, MaxBytes)
	}
	return nil
}

// Open commits pr's files on top of the default branch of repo to branch and
// opens a pull request for it, or updates the one already open for that
// branch. footer is appended to the description. It returns the pull
// request's URL.
func (c *Client) Open(ctx context.Context, repoName string, pr *PullRequest, branch, footer string) (string, error) {
	repo := "/repos/" + repoName
	base, err := c.defaultBranch(ctx, repo)
	if err != nil {
		return "", err
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := c.json(ctx, http.MethodGet, repo+"/git/ref/heads/"+base, nil, &ref); err != nil {
		return "", err
	}
	head := ref.Object.SHA
	if head != pr.BaseSHA {
		var cmp struct {
			Files []struct {
				Filename string `json:"filename"`
			} `json:"files"`
		}
		if err := c.json(ctx, http.MethodGet, repo+"/compare/"+pr.BaseSHA+"..."+head, nil, &cmp); err != nil {
			return "", err
		}
		var clash []string
		for _, f := range cmp.Files {
			if _, ok := pr.Files[f.Filename]; ok {
				clash = append(clash, f.Filename)
			}
		}
		if len(clash) > 0 {
			return "", &Error{Status: http.StatusConflict, Message: "changed on " + base + " since you fetched it: " +
				strings.Join(clash, ", ") + "; fetch the repository again and redo the change"}
		}
	}
	var commit struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := c.json(ctx, http.MethodGet, repo+"/git/commits/"+head, nil, &commit); err != nil {
		return "", err
	}
	var tree struct {
		Tree []struct {
			Path, Mode, Type string
		} `json:"tree"`
	}
	if err := c.json(ctx, http.MethodGet, repo+"/git/trees/"+commit.Tree.SHA+"?recursive=1", nil, &tree); err != nil {
		return "", err
	}
	modes := map[string]string{}
	for _, e := range tree.Tree {
		if e.Type == "blob" {
			modes[e.Path] = e.Mode
		}
	}
	var entries []map[string]any
	for p, content := range pr.Files {
		mode, exists := modes[p]
		if content == nil {
			if exists {
				entries = append(entries, map[string]any{"path": p, "mode": mode, "type": "blob", "sha": nil})
			}
			continue
		}
		if !exists {
			mode = "100644"
		}
		entries = append(entries, map[string]any{"path": p, "mode": mode, "type": "blob", "content": *content})
	}
	if len(entries) == 0 {
		return "", &Error{Status: http.StatusUnprocessableEntity, Message: "nothing to change"}
	}
	var sha struct {
		SHA string `json:"sha"`
	}
	if err := c.json(ctx, http.MethodPost, repo+"/git/trees", map[string]any{"base_tree": commit.Tree.SHA, "tree": entries}, &sha); err != nil {
		return "", err
	}
	message := pr.Title
	if pr.Body != "" {
		message += "\n\n" + pr.Body
	}
	if err := c.json(ctx, http.MethodPost, repo+"/git/commits", map[string]any{"message": message, "tree": sha.SHA, "parents": []string{head}}, &sha); err != nil {
		return "", err
	}
	err = c.json(ctx, http.MethodPost, repo+"/git/refs", map[string]any{"ref": "refs/heads/" + branch, "sha": sha.SHA}, nil)
	var ge *Error
	if errors.As(err, &ge) && ge.Status == http.StatusUnprocessableEntity {
		// this task's own branch from an earlier call: replace it with the new version
		err = c.json(ctx, http.MethodPatch, repo+"/git/refs/heads/"+branch, map[string]any{"sha": sha.SHA, "force": true}, nil)
	}
	if err != nil {
		return "", err
	}
	body := pr.Body + "\n\n---\n" + footer
	owner, _, _ := strings.Cut(repoName, "/")
	var open []struct {
		Number int `json:"number"`
	}
	if err := c.json(ctx, http.MethodGet, repo+"/pulls?state=open&head="+url.QueryEscape(owner+":"+branch), nil, &open); err != nil {
		return "", err
	}
	var out struct {
		URL string `json:"html_url"`
	}
	if len(open) > 0 {
		err = c.json(ctx, http.MethodPatch, fmt.Sprintf("%s/pulls/%d", repo, open[0].Number), map[string]any{"title": pr.Title, "body": body}, &out)
	} else {
		err = c.json(ctx, http.MethodPost, repo+"/pulls", map[string]any{"title": pr.Title, "head": branch, "base": base, "body": body}, &out)
	}
	return out.URL, err
}
