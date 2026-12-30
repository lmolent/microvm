package config

// OAuthSpec declares a host-side OAuth refresh binding. The refresh
// token itself lives in the secret store (RefreshSecret names it);
// the guest only ever sees a placeholder.
type OAuthSpec struct {
	TokenURL      string   `yaml:"token_url"`
	ClientID      string   `yaml:"client_id"`
	RefreshSecret string   `yaml:"refresh_secret"` // secret store name
	APIHosts      []string `yaml:"api_hosts"`
}
