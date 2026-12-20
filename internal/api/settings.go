package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhersson/cavu/internal/auth"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
)

// ChatGPT receives only the session hash. An empty action reads status.
type ChatGPT interface {
	Account(ctx context.Context, session string, action ChatGPTAction) (ChatGPTStatus, error)
	EndSession(session string)
}

type ChatGPTAction struct {
	Action  string `json:"action"`
	Attempt string `json:"attempt"`
}

type ChatGPTStatus struct {
	State      string         `json:"state"`
	Label      string         `json:"label,omitempty"`
	Registered bool           `json:"registered,omitempty"`
	Attempt    *SignInAttempt `json:"attempt,omitempty"`
	Error      string         `json:"error,omitempty"`
	Models     []AccountModel `json:"models,omitzero"`
}

type SignInAttempt struct {
	ID        string    `json:"id"`
	URL       string    `json:"url,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	Candidate string    `json:"candidate,omitempty"`
}

type AccountModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

var ErrAccountConflict = &apiError{http.StatusConflict, "the ChatGPT connection is busy or the sign-in has ended, refresh settings and try again"}

// A bearer token takes precedence in authorize and bypasses the cookie's CSRF check.
func ownerSession(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}

	for _, value := range r.Header.Values("Authorization") {
		if fields := strings.Fields(value); len(fields) > 0 && strings.EqualFold(fields[0], "Bearer") {
			return ""
		}
	}

	return auth.HashToken(c.Value)
}

// instanceSecrets are the secrets the settings tell are set or not, never what they are.
var instanceSecrets = []string{engine.SecretEndpointCredential, engine.SecretForgeToken, engine.SecretForgeAppKey}

// credentialJSON is a named credential as the settings show it: never its secret.
type credentialJSON struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	AppID int64  `json:"app_id,omitempty"`
}

// credentialIn is a credential a request writes whole; its kind follows from its fields.
type credentialIn struct {
	Token  string `json:"token"`
	AppID  int64  `json:"app_id"`
	AppKey string `json:"app_key"`
}

// settings answers with every settable key whose value is not empty, a value
// that is a JSON object as one, whether each instance secret is set, every
// named credential, the VAPID public key, every key's default, every switch's
// default and the most an image of a task may hold.
func (s *server) settings(w http.ResponseWriter, r *http.Request) error {
	return s.replySettings(w, r, ChatGPTAction{})
}

func (s *server) replySettings(w http.ResponseWriter, r *http.Request, action ChatGPTAction) error {
	w.Header().Set("Cache-Control", "no-store")

	session := ownerSession(r)
	if action.Action != "" && (session == "" || s.ChatGPT == nil) {
		return &apiError{http.StatusForbidden, "use a signed-in browser session to manage ChatGPT"}
	}

	all, err := s.Store.Settings(r.Context())
	if err != nil {
		return err
	}

	names, err := s.Store.SecretNames(r.Context())
	if err != nil {
		return err
	}

	settings := map[string]any{}

	for _, k := range engine.SettableKeys() {
		switch v := all[k]; {
		case json.Valid([]byte(v)) && strings.HasPrefix(strings.TrimSpace(v), "{"):
			settings[k] = json.RawMessage(v)
		case v != "":
			settings[k] = v
		}
	}

	credentials, err := s.Store.Credentials(r.Context())
	if err != nil {
		return err
	}

	named := make([]credentialJSON, len(credentials))
	for i, c := range credentials {
		named[i] = credentialJSON{Name: c.Name, Kind: c.Kind, AppID: c.AppID}
	}

	secrets := map[string]bool{}
	for _, name := range instanceSecrets {
		secrets[name] = slices.Contains(names, name)
	}

	out := map[string]any{
		"settings": settings, "secrets": secrets, "forge_credentials": named, "push_key": s.PushKey,
		"defaults": engine.SettingDefaults(), "switches": engine.ProjectSwitches(store.Project{}),
		"image_max_bytes": engine.ImageMaxBytes, "task_images_max_bytes": engine.TaskImagesMaxBytes,
	}

	if mode := all["claude_endpoint_mode"]; all["harness"] == engine.HarnessCodex && mode != "" {
		out["claude_endpoint_mode"] = mode
	}

	if models := engine.OtherModels(all); len(models) > 0 {
		out["other_models"] = models
	}

	if secrets[engine.SecretEndpointCredential] {
		mode, err := s.Store.EndpointCredentialMode(r.Context())
		if err != nil {
			return err
		}

		out["endpoint_credential_mode"] = mode
	}

	if s.ChatGPT != nil && session != "" {
		status, err := s.ChatGPT.Account(r.Context(), session, action)
		if err != nil {
			return err
		}

		out["chatgpt"] = status
	}

	reply(w, http.StatusOK, out)

	return nil
}

// setSettings checks every value before it writes any. A null or empty value
// unsets its key, and an empty secret is removed. A credential is written
// whole, and null removes it.
func (s *server) setSettings(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		ExpectedHarness string                     `json:"expected_harness"`
		Settings        map[string]json.RawMessage `json:"settings"`
		Secrets         map[string]string          `json:"secrets"`
		Forge           map[string]*credentialIn   `json:"forge_credentials"`
		ChatGPT         json.RawMessage            `json:"chatgpt"`
	}

	if err := decode(w, r, &in); err != nil {
		return err
	}

	if in.ChatGPT != nil {
		if in.ExpectedHarness != "" || in.Settings != nil || in.Secrets != nil || in.Forge != nil {
			return &apiError{http.StatusBadRequest, "send ChatGPT actions separately from settings changes"}
		}

		var action ChatGPTAction

		dec := json.NewDecoder(bytes.NewReader(in.ChatGPT))
		dec.DisallowUnknownFields()

		if dec.Decode(&action) == nil {
			switch action.Action {
			case "login", "switch", "logout", "models":
				if action.Attempt == "" {
					return s.replySettings(w, r, action)
				}
			case "confirm", "cancel":
				if action.Attempt != "" {
					return s.replySettings(w, r, action)
				}
			}
		}

		return &apiError{http.StatusBadRequest, "choose a ChatGPT action and include an attempt id only for confirm or cancel"}
	}

	values := make(map[string]string, len(in.Settings))

	for k, raw := range in.Settings {
		v, ok := settingText(raw)
		if !ok {
			return &apiError{http.StatusBadRequest, "settings " + strconv.Quote(k) + ": want a string, null or a JSON object"}
		}

		values[k] = v
	}

	for name := range in.Secrets {
		if !slices.Contains(instanceSecrets, name) {
			return &apiError{http.StatusBadRequest, "secrets " + strconv.Quote(name) + ": want " + strings.Join(instanceSecrets, " or ")}
		}
	}

	changes := make(map[string]*engine.NewCredential, len(in.Forge))

	for name, c := range in.Forge {
		if c != nil {
			changes[name] = &engine.NewCredential{Token: c.Token, AppID: c.AppID, AppKey: c.AppKey}
		} else {
			changes[name] = nil
		}
	}

	if err := s.Loop.ChangeSettingsIfHarness(r.Context(), in.ExpectedHarness, values, in.Secrets, changes); err != nil {
		return err
	}

	return s.settings(w, r)
}

// settingText is the text a value is stored as: a string's own, an object's
// JSON, or "" for null. ok is false for any other JSON value.
func settingText(raw json.RawMessage) (text string, ok bool) {
	var v any

	_ = json.Unmarshal(raw, &v) // decode has read it as JSON

	switch v := v.(type) {
	case nil:
		return "", true
	case string:
		return v, true
	case map[string]any:
		var b bytes.Buffer

		_ = json.Compact(&b, raw)

		return b.String(), true
	}

	return "", false
}
