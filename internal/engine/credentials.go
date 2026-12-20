package engine

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/mhersson/cavu/internal/auth"
	"github.com/mhersson/cavu/internal/store"
)

// The kinds of a named credential.
const (
	CredentialToken = "token" // a personal access token
	CredentialApp   = "app"   // a GitHub App
)

// CredentialSecretName is the vault name of a named credential's secret:
// forge.<name>.token, or forge.<name>.app_key for an App.
func CredentialSecretName(name, kind string) string {
	if kind == CredentialApp {
		return credentialSecretPrefix(name) + "app_key"
	}

	return credentialSecretPrefix(name) + "token"
}

func credentialSecretPrefix(name string) string { return "forge." + name + "." }

// NewCredential is a named credential written whole: Token for a personal
// access token, or AppID with AppKey for a GitHub App.
type NewCredential struct {
	Token  string
	AppID  int64
	AppKey string
}

func (c NewCredential) kind() string {
	if c.Token != "" {
		return CredentialToken
	}

	return CredentialApp
}

func (c NewCredential) valid() bool {
	if c.Token != "" {
		return c.AppID == 0 && c.AppKey == ""
	}

	return c.AppID >= 1 && c.AppKey != ""
}

// ChangeCredentials checks every change, then writes them: a nil change removes its name.
func ChangeCredentials(ctx context.Context, s Store, v *auth.Vault, changes map[string]*NewCredential) error {
	return changeSettings(ctx, s, v, "", nil, nil, changes)
}

func prepareCredentials(v *auth.Vault, changes map[string]*NewCredential, update *store.SettingsUpdate) error {
	update.RemoveCredentials = make(map[string]string)

	for _, name := range slices.Sorted(maps.Keys(changes)) {
		c := changes[name]

		switch {
		case !projectName.MatchString(name):
			return refuse("credential %q: want 1 to 40 of a-z, 0-9 and -", name)
		case c == nil:
			update.RemoveCredentials[name] = credentialSecretPrefix(name)

			continue
		case !c.valid():
			return refuse("credential %q: want a token alone, or an App id of 1 or more with its key", name)
		}

		kind, secret, other := c.kind(), c.Token, CredentialApp
		if kind == CredentialApp {
			secret, other = c.AppKey, CredentialToken
		}

		sealed, err := v.Seal(secret)
		if err != nil {
			return fmt.Errorf("credential %s: %w", name, err)
		}

		update.Secrets[CredentialSecretName(name, kind)] = sealed
		update.Secrets[CredentialSecretName(name, other)] = nil
		update.Credentials = append(update.Credentials, store.Credential{Name: name, Kind: kind, AppID: c.AppID})
	}

	return nil
}
