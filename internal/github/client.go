package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type Client struct {
	token      string
	owner      string
	httpClient *http.Client
	baseURL    string
}

func NewClient(token, owner, baseURL string) *Client {
	base := "https://api.github.com"
	if baseURL != "" {
		base = strings.TrimSuffix(baseURL, "/")
	}
	return &Client{
		token:      token,
		owner:      owner,
		httpClient: &http.Client{Timeout: 30 * time.Second},
		baseURL:    base,
	}
}

type PullRequest struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Merged  bool   `json:"merged"`
	Title   string `json:"title"`
}

type CreatePRRequest struct {
	Title string `json:"title"`
	Head  string `json:"head"`
	Base  string `json:"base"`
	Body  string `json:"body"`
}

func (c *Client) CreatePR(ctx context.Context, repo string, req *CreatePRRequest) (*PullRequest, error) {
	body, _ := json.Marshal(req)
	var pr PullRequest
	err := c.post(ctx, fmt.Sprintf("/repos/%s/%s/pulls", c.owner, repo), string(body), &pr)
	return &pr, err
}

func (c *Client) GetPR(ctx context.Context, repo string, number int) (*PullRequest, error) {
	var pr PullRequest
	err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d", c.owner, repo, number), &pr)
	return &pr, err
}

func (c *Client) CreateBranch(ctx context.Context, repo, branchName, fromSHA string) error {
	body, _ := json.Marshal(map[string]string{
		"ref": "refs/heads/" + branchName,
		"sha": fromSHA,
	})
	return c.postNoResponse(ctx, fmt.Sprintf("/repos/%s/%s/git/refs", c.owner, repo), string(body))
}

func (c *Client) GetDefaultBranch(ctx context.Context, repo string) (string, string, error) {
	var repoInfo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.get(ctx, fmt.Sprintf("/repos/%s/%s", c.owner, repo), &repoInfo); err != nil {
		return "", "", err
	}

	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := c.get(ctx, fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", c.owner, repo, repoInfo.DefaultBranch), &ref); err != nil {
		return "", "", err
	}

	return repoInfo.DefaultBranch, ref.Object.SHA, nil
}

type FileContent struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Content string `json:"content"` // base64 encoded
	SHA     string `json:"sha"`
}

func (c *Client) GetFileContent(ctx context.Context, repo, path, ref string) (*FileContent, error) {
	url := fmt.Sprintf("/repos/%s/%s/contents/%s", c.owner, repo, path)
	if ref != "" {
		url += "?ref=" + ref
	}
	var fc FileContent
	err := c.get(ctx, url, &fc)
	return &fc, err
}

type SearchResult struct {
	TotalCount int          `json:"total_count"`
	Items      []SearchItem `json:"items"`
}

type SearchItem struct {
	Name    string  `json:"name"`
	Path    string  `json:"path"`
	HTMLURL string  `json:"html_url"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	TextMatches []TextMatch `json:"text_matches"`
}

type TextMatch struct {
	Fragment string `json:"fragment"`
}

func (c *Client) SearchCode(ctx context.Context, repo, query string) (*SearchResult, error) {
	q := fmt.Sprintf("%s repo:%s/%s", query, c.owner, repo)
	var result SearchResult
	err := c.get(ctx, fmt.Sprintf("/search/code?q=%s&per_page=10", q), &result)
	return &result, err
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("github API GET %s returned %d: %s", path, resp.StatusCode, string(body))
	}

	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) post(ctx context.Context, path, body string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("github API POST %s returned %d: %s", path, resp.StatusCode, string(respBody))
	}

	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) postNoResponse(ctx context.Context, path, body string) error {
	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("github API POST %s returned %d: %s", path, resp.StatusCode, string(respBody))
	}
	return nil
}
