package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/mhersson/cavu/internal/store"
)

const purposeSecrets = "secrets"

// Vault keeps named secrets sealed in the store under a key derived from the
// master key.
type Vault struct {
	store   *store.Store
	key     []byte
	watches sync.Map // active redactors, keyed by callback address
}

// The adapter identifies sensitive fields. Treating every string as a secret
// would also mask the opaque reference used to resume tasks.
type registration struct {
	Data   json.RawMessage
	Redact []string
}

var errRegistration = errors.New("cannot decode the stored registration, check the data directory")

// Registration opens a credential bundle and returns its sealed revision.
// An absent registration leaves target untouched and has a nil revision.
func (v *Vault) Registration(ctx context.Context, name string, target any) ([]byte, error) {
	sealed, ok, err := v.store.Secret(ctx, store.RegistrationPrefix+name)
	if err != nil || !ok {
		return nil, err
	}

	plain, err := DecryptSecret(v.key, sealed)
	if err != nil {
		return nil, err
	}

	var entry registration
	if json.Unmarshal(plain, &entry) != nil || json.Unmarshal(entry.Data, target) != nil {
		return nil, errRegistration
	}

	return sealed, nil
}

// ReplaceRegistration seals the whole replacement before committing it.
func (v *Vault) ReplaceRegistration(ctx context.Context, name string, revision []byte, data any, redact ...string) ([]byte, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, errors.New("cannot encode account credentials, reconnect the account")
	}

	plain, err := json.Marshal(registration{Data: raw, Redact: redact})
	if err != nil {
		return nil, errors.New("cannot encode the account registration, reconnect the account")
	}

	sealed, err := EncryptSecret(v.key, plain)
	if err != nil {
		return nil, err
	}

	if err := v.store.ReplaceRegistration(ctx, name, revision, sealed); err != nil {
		return nil, err
	}

	v.watches.Range(func(k, _ any) bool {
		add := k.(*func(...string))
		(*add)(append([]string{string(plain), string(raw)}, redact...)...)

		return true
	})

	return sealed, nil
}

// WatchRegistrations extends a running action's redaction set before a
// replacement credential can be used. Subscribe before taking the snapshot.
func (v *Vault) WatchRegistrations(add func(...string)) func() {
	v.watches.Store(&add, true)

	return func() { v.watches.Delete(&add) }
}

// NewVault returns a vault sealing with the "secrets" subkey of master.
func NewVault(s *store.Store, master []byte) (*Vault, error) {
	key, err := DeriveKey(master, purposeSecrets)
	if err != nil {
		return nil, err
	}

	return &Vault{store: s, key: key}, nil
}

// Seal prepares a secret for an atomic settings update.
func (v *Vault) Seal(value string) ([]byte, error) {
	return EncryptSecret(v.key, []byte(value))
}

// Set seals value and stores it under name, replacing any previous value.
func (v *Vault) Set(ctx context.Context, name, value string) error {
	sealed, err := v.Seal(value)
	if err != nil {
		return err
	}

	return v.store.PutSecret(ctx, name, sealed)
}

// Get returns the plaintext stored under name; false when unset. A blob that
// does not decrypt is an error wrapping ErrDecrypt.
func (v *Vault) Get(ctx context.Context, name string) (string, bool, error) {
	return v.GetForMode(ctx, name, "")
}

// GetForMode refuses a credential saved for another endpoint mode before decryption.
func (v *Vault) GetForMode(ctx context.Context, name, mode string) (string, bool, error) {
	sealed, ok, err := v.store.SecretForMode(ctx, name, mode)
	if err != nil || !ok {
		return "", false, err
	}

	plain, err := DecryptSecret(v.key, sealed)
	if err != nil {
		return "", false, fmt.Errorf("secret %q: %w", name, err)
	}

	return string(plain), true, nil
}

// Delete removes the secret name; an unknown name is a no-op.
func (v *Vault) Delete(ctx context.Context, name string) error {
	return v.store.DeleteSecret(ctx, name)
}

// Values returns the secrets for redaction without opening excluded names.
func (v *Vault) Values(ctx context.Context, excludedNames ...string) ([]string, error) {
	names, err := v.store.SecretNames(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]string, 0, len(names))

	for _, name := range names {
		if slices.Contains(excludedNames, name) {
			continue
		}

		val, ok, err := v.Get(ctx, name)
		if err != nil {
			return nil, err
		}

		if ok {
			out = append(out, val)

			if strings.HasPrefix(name, store.RegistrationPrefix) {
				var entry registration
				if json.Unmarshal([]byte(val), &entry) != nil {
					return nil, errRegistration
				}

				out = append(out, string(entry.Data))
				out = append(out, entry.Redact...)
			}
		}
	}

	return out, nil
}
