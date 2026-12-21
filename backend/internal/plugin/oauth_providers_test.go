package plugin

import (
	"encoding/json"
	"testing"
)

func TestOAuthProvidersParsesLegacyObject(t *testing.T) {
	var providers OAuthProviders
	if err := json.Unmarshal([]byte(`{
		"authorization_url": "https://auth.example/authorize",
		"token_url": "https://auth.example/token",
		"client_id": "legacy-client",
		"redirect_uri": "https://doimus.com/callback",
		"scopes": ["read"]
	}`), &providers); err != nil {
		t.Fatalf("unmarshal legacy oauth: %v", err)
	}
	key, provider, ok := providers.Resolve("")
	if !ok || provider == nil {
		t.Fatal("legacy provider should resolve for empty key")
	}
	if key != "" || provider.ClientID != "legacy-client" {
		t.Fatalf("resolved key=%q provider=%+v", key, provider)
	}
}

func TestOAuthProvidersParsesMap(t *testing.T) {
	var providers OAuthProviders
	if err := json.Unmarshal([]byte(`{
		"google": {
			"authorization_url": "https://accounts.google.com/o/oauth2/v2/auth",
			"token_url": "https://oauth2.googleapis.com/token",
			"client_id": "google-client",
			"auth_params": {"access_type": "offline"},
			"pkce": true
		},
		"dropbox": {
			"authorization_url": "https://www.dropbox.com/oauth2/authorize",
			"token_url": "https://api.dropboxapi.com/oauth2/token",
			"client_id": "dropbox-client",
			"pkce": true
		}
	}`), &providers); err != nil {
		t.Fatalf("unmarshal multi-provider oauth: %v", err)
	}
	key, google, ok := providers.Resolve("google")
	if !ok || key != "google" || google.ClientID != "google-client" {
		t.Fatalf("google resolution failed: key=%q ok=%v provider=%+v", key, ok, google)
	}
	if !google.PKCE || google.AuthParams["access_type"] != "offline" {
		t.Fatalf("google provider options lost: %+v", google)
	}
	if _, _, ok := providers.Resolve(""); ok {
		t.Fatal("empty key must not pick a provider when several are declared")
	}
	if _, _, ok := providers.Resolve("missing"); ok {
		t.Fatal("unknown provider key should not resolve")
	}
}
