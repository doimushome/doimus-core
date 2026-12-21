package plugin

import (
	"encoding/json"
	"fmt"

	"github.com/doimus/backend/internal/registry"
)

// OAuthProviders is the parsed `doimus.oauth` manifest block. It accepts the
// legacy single-provider object (stored under the empty provider key) and a
// map of providerKey -> provider for plugins that connect several providers.
type OAuthProviders struct {
	providers map[string]*registry.OAuthProvider
}

// providerKeys lists the JSON keys that identify a legacy single provider.
var oauthProviderFieldKeys = map[string]bool{
	"authorization_url": true,
	"token_url":         true,
	"client_id":         true,
	"client_secret":     true,
	"client_secret_env": true,
	"scopes":            true,
	"redirect_uri":      true,
	"auth_params":       true,
	"pkce":              true,
}

func (o *OAuthProviders) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	legacy := false
	for key := range raw {
		if oauthProviderFieldKeys[key] {
			legacy = true
			break
		}
	}
	if legacy {
		var p registry.OAuthProvider
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		o.providers = map[string]*registry.OAuthProvider{"": &p}
		return nil
	}
	out := make(map[string]*registry.OAuthProvider, len(raw))
	for key, value := range raw {
		var p registry.OAuthProvider
		if err := json.Unmarshal(value, &p); err != nil {
			return fmt.Errorf("oauth provider %q: %w", key, err)
		}
		out[key] = &p
	}
	o.providers = out
	return nil
}

// Resolve returns the canonical provider key and config. An empty key resolves
// to the legacy provider or, when there is exactly one named provider, to that
// one. A multi-provider plugin requires a named key.
func (o *OAuthProviders) Resolve(key string) (string, *registry.OAuthProvider, bool) {
	if o == nil || len(o.providers) == 0 {
		return "", nil, false
	}
	if key != "" {
		p, ok := o.providers[key]
		return key, p, ok
	}
	if p, ok := o.providers[""]; ok {
		return "", p, true
	}
	if len(o.providers) == 1 {
		for k, p := range o.providers {
			return k, p, true
		}
	}
	return "", nil, false
}

// All returns every configured provider keyed by its canonical key.
func (o *OAuthProviders) All() map[string]*registry.OAuthProvider {
	if o == nil {
		return nil
	}
	return o.providers
}
