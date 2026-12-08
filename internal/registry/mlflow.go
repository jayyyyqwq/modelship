package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxBody = 1 << 20

// MLflow talks to the REST API of an MLflow tracking server with a model registry.
type MLflow struct {
	base  *url.URL
	token string
	http  *http.Client
}

// NewMLflow validates baseURL and returns a client. token, if not empty, is sent as a bearer token.
func NewMLflow(baseURL, token string) (*MLflow, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("registry URL %q must be an http(s) URL", baseURL)
	}
	return &MLflow{base: u, token: token, http: &http.Client{Timeout: 10 * time.Second}}, nil
}

type versionResponse struct {
	ModelVersion struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Source  string `json:"source"`
		Status  string `json:"status"`
	} `json:"model_version"`
	ErrorCode string `json:"error_code"`
	Message   string `json:"message"`
}

// Resolve implements Registry.
func (m *MLflow) Resolve(ctx context.Context, name, version, alias string) (Resolved, error) {
	if name == "" || (version == "") == (alias == "") {
		return Resolved{}, errors.New("need a model name and exactly one of version and alias")
	}
	q := url.Values{"name": {name}}
	path := "/api/2.0/mlflow/model-versions/get"
	what := fmt.Sprintf("%s version %s", name, version)
	if version != "" {
		q.Set("version", version)
	} else {
		path = "/api/2.0/mlflow/registered-models/alias"
		q.Set("alias", alias)
		what = fmt.Sprintf("%s alias %q", name, alias)
	}

	endpoint := *m.base
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + path
	endpoint.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return Resolved{}, err
	}
	req.Header.Set("Accept", "application/json")
	if m.token != "" {
		req.Header.Set("Authorization", "Bearer "+m.token)
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return Resolved{}, fmt.Errorf("registry unreachable: %w", err)
	}
	defer resp.Body.Close()

	var body versionResponse
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return Resolved{}, fmt.Errorf("reading registry response: %w", err)
	}
	if err := json.Unmarshal(raw, &body); err != nil && resp.StatusCode == http.StatusOK {
		return Resolved{}, fmt.Errorf("registry returned something that is not JSON: %w", err)
	}

	switch {
	case resp.StatusCode == http.StatusNotFound || body.ErrorCode == "RESOURCE_DOES_NOT_EXIST":
		return Resolved{}, fmt.Errorf("%s: %w", what, ErrNotFound)
	case resp.StatusCode != http.StatusOK:
		return Resolved{}, fmt.Errorf("registry answered %d for %s", resp.StatusCode, what)
	}

	mv := body.ModelVersion
	if mv.Version == "" || mv.Source == "" {
		return Resolved{}, fmt.Errorf("registry returned an incomplete record for %s", what)
	}
	if mv.Status != "" && mv.Status != "READY" {
		return Resolved{}, fmt.Errorf("%s is not ready (status %s)", what, mv.Status)
	}
	return Resolved{Name: name, Version: mv.Version, URI: mv.Source}, nil
}
