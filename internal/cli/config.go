package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Config stored at ~/.eurobase/config.json
type Config struct {
	Token         string `json:"token"`
	Email         string `json:"email"`
	ActiveProject string `json:"active_project"`
	ProjectSlug   string `json:"project_slug"`
	APIURL        string `json:"api_url"`
}

// DefaultAPIURL returns the default Eurobase API URL.
func DefaultAPIURL() string { return "https://api.eurobase.app" }

// ConfigPath returns the path to the config file (~/.eurobase/config.json).
func ConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".eurobase", "config.json")
}

// LoadConfig reads the config from disk. Returns a default config if the file
// does not exist.
func LoadConfig() (*Config, error) {
	cfg := &Config{APIURL: DefaultAPIURL()}
	data, err := os.ReadFile(ConfigPath())
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, fmt.Errorf("reading config: %w", err)
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	if cfg.APIURL == "" {
		cfg.APIURL = DefaultAPIURL()
	}
	return cfg, nil
}

// SaveConfig writes the config to disk, creating the directory if needed.
func SaveConfig(cfg *Config) error {
	dir := filepath.Dir(ConfigPath())
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("creating config dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding config: %w", err)
	}
	if err := os.WriteFile(ConfigPath(), data, 0600); err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	return nil
}

// APIClient makes authenticated HTTP requests to the platform API.
type APIClient struct {
	BaseURL    string
	Token      string
	httpClient *http.Client
}

// NewClientFromConfig loads the config and returns an authenticated API client.
func NewClientFromConfig() (*APIClient, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("not logged in — run `eurobase login` first")
	}
	baseURL := cfg.APIURL
	if baseURL == "" {
		baseURL = DefaultAPIURL()
	}
	return &APIClient{
		BaseURL: baseURL,
		Token:   cfg.Token,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}, nil
}

// FunctionInvokeTimeout is the CLI's wait for an edge-function invocation:
// above the gateway's 70 s for invocations (a paid-plan function may run
// 60 s), where every other call keeps the 30 s client timeout.
const FunctionInvokeTimeout = 80 * time.Second

// WithTimeout returns a copy of the client with another request timeout.
func (c *APIClient) WithTimeout(d time.Duration) *APIClient {
	cp := *c
	hc := *c.httpClient
	hc.Timeout = d
	cp.httpClient = &hc
	return &cp
}

func (c *APIClient) do(method, path string, body interface{}) ([]byte, error) {
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encoding request body: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}

	url := c.BaseURL + path
	req, err := http.NewRequest(method, url, reqBody)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("API error %d: %s", resp.StatusCode, string(respBody))
	}

	return respBody, nil
}

// Get performs an authenticated GET request.
func (c *APIClient) Get(path string) ([]byte, error) {
	return c.do(http.MethodGet, path, nil)
}

// Post performs an authenticated POST request with a JSON body.
func (c *APIClient) Post(path string, body interface{}) ([]byte, error) {
	return c.do(http.MethodPost, path, body)
}

// Patch performs an authenticated PATCH request with a JSON body.
func (c *APIClient) Patch(path string, body interface{}) ([]byte, error) {
	return c.do(http.MethodPatch, path, body)
}

// Put performs an authenticated PUT request with a JSON body.
func (c *APIClient) Put(path string, body interface{}) ([]byte, error) {
	return c.do(http.MethodPut, path, body)
}

// Delete performs an authenticated DELETE request.
func (c *APIClient) Delete(path string) ([]byte, error) {
	return c.do(http.MethodDelete, path, nil)
}

// GetRaw performs an authenticated GET and returns the raw response (for
// streaming or file downloads). The caller must close the response body.
func (c *APIClient) GetRaw(path string) (*http.Response, error) {
	url := c.BaseURL + path
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("API error %d: %s", resp.StatusCode, string(body))
	}
	return resp, nil
}

// RequireProject returns an error if no active project is set in the config.
func RequireProject(cfg *Config) error {
	if cfg.ActiveProject == "" {
		return fmt.Errorf("no active project — run `eurobase switch <slug>` first")
	}
	return nil
}

// ProjectLabel returns a human-readable identifier for the active project,
// e.g. `predwell (0515e4e2-…)`, or just the ID when the slug is unknown.
// Mutating commands print this so the target of a deploy/delete is always
// visible (issue #192).
func ProjectLabel(cfg *Config) string {
	if cfg.ProjectSlug != "" {
		return fmt.Sprintf("%s (%s)", cfg.ProjectSlug, cfg.ActiveProject)
	}
	return cfg.ActiveProject
}

// ProjectRef is the minimal identity of a project as returned by /v1/tenants.
type ProjectRef struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
}

// ReconcileActiveProject updates cfg's active project against the account's
// project list at login time (issue #192). A single-project account is
// auto-selected. Otherwise a previously stored selection is kept only if it
// still exists in this account's list (healing a stale or missing slug);
// a selection pointing at another account's or a deleted project is cleared
// so later mutating commands fail fast instead of silently targeting it.
func ReconcileActiveProject(cfg *Config, projects []ProjectRef) {
	if len(projects) == 1 {
		cfg.ActiveProject = projects[0].ID
		cfg.ProjectSlug = projects[0].Slug
		return
	}
	if cfg.ActiveProject == "" {
		return
	}
	for _, p := range projects {
		if p.ID == cfg.ActiveProject {
			cfg.ProjectSlug = p.Slug
			return
		}
	}
	cfg.ActiveProject = ""
	cfg.ProjectSlug = ""
}
