package egress

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestOAuthStoreRefreshAndCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		r.ParseForm()
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh-1" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "access-1", "expires_in": 3600, "refresh_token": "refresh-2",
		})
	}))
	defer srv.Close()
	store := NewOAuthStore([]OAuthBinding{{
		Name: "agy", TokenURL: srv.URL, ClientID: "client",
		RefreshToken: "refresh-1", APIHosts: []string{"api.example.com"},
		Placeholder: "microvm_ph_x",
	}})
	tok, err := store.AccessToken(context.Background(), "agy")
	if err != nil || tok != "access-1" {
		t.Fatalf("AccessToken = %q, %v", tok, err)
	}
	// Second call is served from cache (no extra refresh).
	tok, err = store.AccessToken(context.Background(), "agy")
	if err != nil || tok != "access-1" || calls.Load() != 1 {
		t.Fatalf("cached AccessToken = %q, calls=%d, %v", tok, calls.Load(), err)
	}
	if _, err := store.AccessToken(context.Background(), "unknown"); err == nil {
		t.Fatal("unknown binding accepted")
	}
	if got := store.BindingsForHost("api.example.com", 443); len(got) != 1 || got[0].Name != "agy" {
		t.Fatalf("BindingsForHost = %+v", got)
	}
}
