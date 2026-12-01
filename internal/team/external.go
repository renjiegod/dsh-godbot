package team

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// ExternalReads gives the isolated acceptance harness an update source and
// repository counter. There is no process launcher in the read-only service.
type ExternalReads struct {
	Client       *http.Client
	RepoStarsURL string
	Update       func(ctx context.Context, operation, mode string) Reply
}

var readClient = &http.Client{
	Timeout: 12 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (s *Service) externalJSON(ctx context.Context, address, key string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("User-Agent", "Godbot/"+s.config.Version)
	client := s.config.External.Client
	if client == nil {
		client = readClient
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return errors.New("upstream refused the request")
	}
	body, err := readLimited(res.Body, 2<<20)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, dest)
}

func (s *Service) discoverModels(v *readView, body object) Reply {
	baseURL, key := str(body["baseURL"]), strings.TrimSpace(str(body["key"]))
	api := str(body["api"])
	if id := str(body["provider"]); id != "" {
		if cfg := obj(obj(v.modelConfig("llm-pi-ai")["providers"])[id]); cfg != nil && baseURL == "" {
			// Preview reads the imported catalog for configured already-known
			// providers; the migrated vault doesn't lend provider keys to HTTP.
			return Success(objects(cfg["models"]))
		}
	}
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || base.Hostname() == "" || base.User != nil || base.Fragment != "" ||
		(base.Scheme != "http" && base.Scheme != "https") {
		return Failure("bot/invalid", "Enter an HTTP or HTTPS provider endpoint.")
	}
	if api != "" && !slices.Contains(protocols, api) {
		return Failure("bot/invalid", "Unknown provider API.")
	}
	if strings.ContainsAny(key, "\r\n") {
		return Failure("bot/invalid", "Invalid provider key.")
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/models"
	var result struct {
		Data []object `json:"data"`
	}
	if err := s.externalJSON(v.ctx, base.String(), key, &result); err != nil {
		return Failure("bot/refused", "Could not list the provider's models.")
	}
	out := []object{}
	for _, model := range result.Data[:min(500, len(result.Data))] {
		id := str(model["id"])
		if id == "" {
			continue
		}
		projected := selectKeys(model, "id", "name", "contextWindow", "maxTokens", "inputModalities")
		if str(projected["name"]) == "" {
			projected["name"] = id
		}
		if id == "deepseek-flash" {
			projected["contextWindow"] = nonNull(model["contextWindow"], 1_000_000)
			projected["inputModalities"] = nonNull(model["inputModalities"], []string{"text", "image"})
		}
		out = append(out, projected)
	}
	return Success(out)
}

type starReceipt struct {
	mu    sync.Mutex
	count *int64
	at    time.Time
}

func (s *Service) repoStars(v *readView) Reply {
	endpoint := s.config.External.RepoStarsURL
	if endpoint == "" {
		return Success(nil)
	}
	stars := &s.stars
	stars.mu.Lock()
	defer stars.mu.Unlock()
	if stars.count != nil && s.config.Now().Sub(stars.at) < time.Hour {
		return Success(*stars.count)
	}
	var result struct {
		Count *int64 `json:"stargazers_count"`
	}
	if s.externalJSON(v.ctx, endpoint, "", &result) == nil && result.Count != nil && *result.Count >= 0 {
		stars.count, stars.at = result.Count, s.config.Now()
	}
	if stars.count != nil {
		return Success(*stars.count)
	}
	return Success(nil)
}
