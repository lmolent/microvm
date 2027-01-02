package egress

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OAuthBinding is one oauth: entry resolved host-side: the refresh
// token never enters the guest; the guest sees only Placeholder and
// the broker substitutes a fresh access token for bound API hosts.
type OAuthBinding struct {
	Name         string   `json:"name"`
	TokenURL     string   `json:"token_url"`
	ClientID     string   `json:"client_id"`
	RefreshToken string   `json:"refresh_token"`
	APIHosts     []string `json:"api_hosts"`
	Placeholder  string   `json:"placeholder"`
}

// OAuthStore refreshes and caches access tokens per binding.
type OAuthStore struct {
	mu       sync.Mutex
	bindings map[string]*OAuthBinding
	cached   map[string]oauthCache
	client   *http.Client
}

type oauthCache struct {
	token     string
	expiresAt time.Time
}

func NewOAuthStore(bindings []OAuthBinding) *OAuthStore {
	s := &OAuthStore{
		bindings: map[string]*OAuthBinding{},
		cached:   map[string]oauthCache{},
		client:   &http.Client{Timeout: 15 * time.Second},
	}
	for i := range bindings {
		b := bindings[i]
		s.bindings[b.Name] = &b
	}
	return s
}

// AccessToken returns a valid access token for name, refreshing when
// expired or never fetched.
func (s *OAuthStore) AccessToken(ctx context.Context, name string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bindings[name]
	if !ok {
		return "", fmt.Errorf("unknown oauth binding %q", name)
	}
	if c, ok := s.cached[name]; ok && c.token != "" && time.Now().Add(30*time.Second).Before(c.expiresAt) {
		return c.token, nil
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", b.RefreshToken)
	if b.ClientID != "" {
		form.Set("client_id", b.ClientID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("oauth refresh: %w", err)
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken  string `json:"access_token"`
		ExpiresIn    int    `json:"expires_in"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return "", fmt.Errorf("oauth refresh response: %w", err)
	}
	if resp.StatusCode != http.StatusOK || tok.AccessToken == "" {
		return "", fmt.Errorf("oauth refresh: HTTP %d", resp.StatusCode)
	}
	if tok.RefreshToken != "" {
		b.RefreshToken = tok.RefreshToken
	}
	expires := time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	if tok.ExpiresIn == 0 {
		expires = time.Now().Add(10 * time.Minute)
	}
	s.cached[name] = oauthCache{token: tok.AccessToken, expiresAt: expires}
	return tok.AccessToken, nil
}

// BindingsForHost returns OAuth bindings for host:port (entries
// without a port bind 443 only, matching secret bindings).
func (s *OAuthStore) BindingsForHost(host string, port int) []OAuthBinding {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []OAuthBinding
	for _, b := range s.bindings {
		for _, h := range b.APIHosts {
			name, p, err := net.SplitHostPort(h)
			if err == nil {
				if port != atoiOr(p, 0) {
					continue
				}
			} else {
				name = h
				if port != 443 {
					continue
				}
			}
			if strings.EqualFold(name, host) {
				out = append(out, *b)
				break
			}
		}
	}
	return out
}

