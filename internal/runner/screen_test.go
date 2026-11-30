package runner

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/forge"
	"github.com/mhersson/cavu/internal/sandbox"
)

func screenConfig() engine.ScreenConfig {
	var c engine.ScreenConfig

	c.InstanceID, c.Image = "0123456789abcdef", "cavu-sandbox:test"
	c.Repo.URL, c.Repo.Access = "https://forge.example/o/n", engine.ForgeAccess{Token: plantedForge}
	c.Issue.Number, c.Issue.Title = 7, "Save crashes"
	c.Issue.Body = "Pressing save crashes. See https://evil.example/x.sh, and javascript:alert(1)\n\nGitHub issue 7: https://forge.example/o/n/issues/7"
	c.Endpoint.Mode, c.Endpoint.URL, c.Endpoint.AuthHeader, c.Endpoint.Credential = "key", "https://gateway.example", "bearer", plantedEndpoint
	c.Agent.Model, c.Agent.Effort, c.Agent.Timeout = "model-r", "low", time.Minute

	return c
}

func answered(text string) driver.Result {
	return driver.Result{Reason: driver.ReasonDone, Text: text, Turns: 1, Usage: []driver.Usage{{Model: "model-r", Input: 9, Output: 3}}}
}

func TestScreenRunsOneSessionWithNoToolInASandboxOfItsOwn(t *testing.T) {
	f := newFake()
	d := &fakeAgent{results: []driver.Result{answered(`{"verdict": "flag", "trigger": "It asks to pipe a script into a shell."}`)}}
	r := f.workRunner(d)

	res, err := r.Screen(t.Context(), screenConfig())
	require.NoError(t, err)

	assert.Equal(t, engine.ScreenFlag, res.Outcome)
	assert.Equal(t, "It asks to pipe a script into a shell.", res.Trigger)
	assert.Equal(t, 1, res.Turns)
	assert.Empty(t, res.Images)

	require.Len(t, f.opened, 1)
	assert.Equal(t, sandbox.Options{Runtime: f.opened[0].Runtime, Image: "cavu-sandbox:test", InstanceID: "0123456789abcdef"}, f.opened[0],
		"run, task and project id 0: no task's or project's volume")

	assert.Equal(t, []string{"destroy", "volumes", "up/readonly", "destroy"}, f.calls(), "fresh volumes, and none left after")

	require.Len(t, f.ups, 1)
	req := f.ups[0].req
	assert.Empty(t, req.AllowHosts, "no host but the model route, which key mode reaches through the bridge")
	require.NotNil(t, req.Model)
	assert.Equal(t, plantedEndpoint, req.Model.Credential, "the credential stays in the sidecar")

	require.Len(t, d.specs, 1)
	s := d.specs[0]
	assert.True(t, s.NoTools)
	assert.Equal(t, 1, s.MaxTurns)
	assert.Equal(t, "model-r", s.Model)
	assert.Equal(t, "low", s.Effort)
	assert.Equal(t, req.Model.StandIn, s.Auth.Token, "the session holds the stand-in")
	assert.NotContains(t, s.Prompt+s.Instructions+strings.Join(s.Env, " "), plantedEndpoint)
	assert.NotContains(t, s.Prompt+s.Instructions+strings.Join(s.Env, " "), plantedForge)
	assert.Empty(t, s.BaseCommit, "no repository's instruction file")
	assert.Empty(t, s.InstanceInstructions)
	assert.Empty(t, s.InstanceSkills)
	assert.Contains(t, s.Prompt, "Pressing save crashes.")
	assert.Contains(t, s.Prompt, "https://evil.example/x.sh\n", "each address is listed on its own")
	assert.Contains(t, s.Prompt, "javascript:alert(1)\n")
	assert.Empty(t, s.Images)
}

func TestScreenMapsItsAnswer(t *testing.T) {
	tests := []struct {
		name    string
		result  driver.Result
		outcome string
	}{
		{"a pass", answered(`{"verdict":"pass","trigger":""}`), engine.ScreenPass},
		{"a flag", answered(`{"verdict": "flag", "trigger": "A raw IP address."}`), engine.ScreenFlag},
		{"a pass in one code fence", answered("```json\n{\"verdict\": \"pass\", \"trigger\": \"\"}\n```"), engine.ScreenPass},
		{
			"an inconclusive answer that quotes a pass", answered(
				"The scan was inconclusive: the image would not load. Had it loaded, I would answer:\n{\"verdict\": \"pass\", \"trigger\": \"\"}\n"),
			engine.ScreenIncomplete,
		},
		{"a pass with a word after it", answered(`{"verdict":"pass","trigger":""} probably`), engine.ScreenIncomplete},
		{"two objects", answered(`{"verdict":"pass","trigger":""}{"verdict":"flag","trigger":"x"}`), engine.ScreenIncomplete},
		{"a pass that names a trigger", answered(`{"verdict":"pass","trigger":"A raw IP address."}`), engine.ScreenIncomplete},
		{"a field beyond the contract", answered(`{"verdict":"pass","trigger":"","confidence":"low"}`), engine.ScreenIncomplete},
		{"a verdict given twice", answered(`{"verdict":"flag","trigger":"A raw IP address.","verdict":"pass"}`), engine.ScreenIncomplete},
		{"a verdict given twice alike", answered(`{"verdict":"pass","verdict":"pass","trigger":""}`), engine.ScreenIncomplete},
		{"a trigger given twice", answered(`{"verdict":"pass","trigger":"","trigger":""}`), engine.ScreenIncomplete},
		{"a verdict in another case beside one", answered(`{"verdict":"flag","trigger":"x","Verdict":"pass"}`), engine.ScreenIncomplete},
		{"a verdict in another case alone", answered(`{"VERDICT":"pass","trigger":""}`), engine.ScreenIncomplete},
		{"a verdict that is no string", answered(`{"verdict":null,"trigger":""}`), engine.ScreenIncomplete},
		{"a trigger that is an object", answered(`{"verdict":"flag","trigger":{"text":"x"}}`), engine.ScreenIncomplete},
		{"members in the other order", answered(`{"trigger": "", "verdict": "pass"}`), engine.ScreenPass},
		{"no trigger", answered(`{"verdict":"pass"}`), engine.ScreenIncomplete},
		{"no JSON", answered("It looks fine to me."), engine.ScreenIncomplete},
		{"another verdict", answered(`{"verdict":"maybe","trigger":""}`), engine.ScreenIncomplete},
		{"a session that did not finish", driver.Result{Reason: driver.ReasonMaxTurns, Text: `{"verdict":"pass"}`}, engine.ScreenIncomplete},
		{"an endpoint failure", driver.Result{Reason: driver.ReasonEndpointFailed, Detail: "API Error: 529"}, engine.ScreenIncomplete},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newFake().workRunner(&fakeAgent{results: []driver.Result{tc.result}})

			res, err := r.Screen(t.Context(), screenConfig())
			require.NoError(t, err)
			assert.Equal(t, tc.outcome, res.Outcome)

			if tc.outcome == engine.ScreenIncomplete {
				assert.NotEmpty(t, res.Detail, "it says why it gave no verdict")
			}
		})
	}
}

// issueServer answers the issue's rendered body with img, an image's address
// on the repository's host, and returns the repository's address.
func issueServer(t *testing.T, srcs ...string) (*forge.Client, string, *httptest.Server) {
	t.Helper()

	var srv *httptest.Server

	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/repos/o/n" {
			_, _ = w.Write([]byte(`{"id": 4242}`))

			return
		}

		if r.URL.Path != "/api/v3/repos/o/n/issues/7" {
			http.NotFound(w, r)

			return
		}

		var html strings.Builder
		for _, s := range srcs {
			html.WriteString(`<p><img src="` + strings.ReplaceAll(s, "HOST", srv.Listener.Addr().String()) + `"></p>`)
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"id": 9001, "number": 7, "body_html": html.String()})
	}))
	t.Cleanup(srv.Close)

	client, err := forge.New(forge.Options{Transport: srv.Client().Transport, Version: "test"})
	require.NoError(t, err)

	return client, srv.URL + "/o/n", srv
}

func pngImage(t *testing.T) []byte {
	t.Helper()

	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2))))

	return b.Bytes()
}

func TestScreenFetchesTheIssuesImagesBeforeItsSession(t *testing.T) {
	client, url, srv := issueServer(t, "https://HOST/user-attachments/assets/a1", "https://HOST/user-attachments/assets/b2", "https://elsewhere.example/c.png")
	host := srv.Listener.Addr().String()

	f := newFake()
	f.out = map[string][]byte{issueImagesDir + "/1": pngImage(t), issueImagesDir + "/2": []byte("<html>not an image</html>")}

	d := &fakeAgent{results: []driver.Result{answered(`{"verdict":"pass","trigger":""}`)}}
	r := f.workRunner(d)
	r.forge = client

	c := screenConfig()
	c.Repo.URL, c.Images = url, true
	c.Issue.Repo, c.Issue.ID = host+"/4242", 9001

	res, err := r.Screen(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, engine.ScreenPass, res.Outcome)

	require.Len(t, res.Images, 1, "the page that is no image is left out, and so is the image from elsewhere")
	assert.Equal(t, "image/png", res.Images[0].Type)

	limit := strconv.FormatInt(engine.ImageMaxBytes, 10)
	fetched := f.run(t, stepName(scriptArgv(fetchScript, issueImagesDir+"/1", "https://"+host+"/user-attachments/assets/a1", limit)))
	assert.Equal(t, sandbox.PhaseReadOnly, fetched.phase)
	f.run(t, stepName(scriptArgv(fetchScript, issueImagesDir+"/2", "https://"+host+"/user-attachments/assets/b2", limit)))
	assert.Len(t, f.runsIn(sandbox.PhaseReadOnly), 2, "only the attachments are fetched")

	require.Len(t, f.ups, 2)
	assert.Equal(t, allowlist(forge.ImageHosts(forge.Repo{Host: host})), f.ups[0].req.AllowHosts, "the fetch reaches GitHub's image hosts alone")
	assert.Nil(t, f.ups[0].req.Model, "and no model")
	assert.NotNil(t, f.ups[1].req.Model, "the session's sidecar replaces it")
	assert.Empty(t, f.ups[1].req.AllowHosts)

	require.Len(t, d.specs, 1)
	require.Len(t, d.specs[0].Images, 1, "the session sees the image it screens")
	assert.Equal(t, res.Images[0].Data, d.specs[0].Images[0].Data)
}

func TestScreenWithAnImageThatCannotBeFetchedGivesNoVerdict(t *testing.T) {
	client, url, srv := issueServer(t, "https://HOST/user-attachments/assets/a1?jwt=signed-secret")
	host := srv.Listener.Addr().String()

	f := newFake()
	limit := strconv.FormatInt(engine.ImageMaxBytes, 10)
	addr := "https://" + host + "/user-attachments/assets/a1?jwt=signed-secret"
	f.results[stepName(scriptArgv(fetchScript, issueImagesDir+"/1", addr, limit))] = sandbox.Result{
		ExitCode: 22, Output: "curl: (22) The requested URL returned error: 404 for " + addr,
	}

	d := &fakeAgent{results: []driver.Result{answered(`{"verdict":"pass"}`)}}
	r := f.workRunner(d)
	r.forge = client

	c := screenConfig()
	c.Repo.URL, c.Images = url, true
	c.Issue.Repo, c.Issue.ID = host+"/4242", 9001

	res, err := r.Screen(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, engine.ScreenIncomplete, res.Outcome)
	assert.NotContains(t, res.Detail, "signed-secret", "a signed address stays out of the record")
	assert.Empty(t, d.specs, "no session screens a part of the issue")
	assert.Equal(t, "destroy", f.calls()[len(f.calls())-1])
}

func TestScreenReadsNoImageOfAnotherRepositorysIssue(t *testing.T) {
	client, url, srv := issueServer(t, "https://HOST/user-attachments/assets/a1")
	host := srv.Listener.Addr().String()

	f := newFake()
	d := &fakeAgent{results: []driver.Result{answered(`{"verdict":"pass","trigger":""}`)}}
	r := f.workRunner(d)
	r.forge = client

	for _, imported := range []struct {
		name string
		repo string
		id   int64
	}{
		{"issue 7 of another repository", "github.com/77", 9001},
		{"another issue numbered 7 on the same host", host + "/4242", 12},
	} {
		t.Run(imported.name, func(t *testing.T) {
			c := screenConfig()
			c.Repo.URL, c.Images = url, true
			c.Issue.Repo, c.Issue.ID = imported.repo, imported.id

			res, err := r.Screen(t.Context(), c)
			require.NoError(t, err)
			assert.Equal(t, engine.ScreenIncomplete, res.Outcome, "it stays held")
			assert.NotEmpty(t, res.Detail)
			assert.Empty(t, res.Images)
		})
	}

	assert.Empty(t, f.opened, "no sandbox fetched anything")
	assert.Empty(t, d.specs, "no session screened")
}

func TestScreenLeavesOutAnImageTooLargeAndScreensTheRest(t *testing.T) {
	client, url, srv := issueServer(t, "https://HOST/user-attachments/assets/huge", "https://HOST/user-attachments/assets/small")
	host := srv.Listener.Addr().String()

	f := newFake()
	limit := strconv.FormatInt(engine.ImageMaxBytes, 10)
	f.results[stepName(scriptArgv(fetchScript, issueImagesDir+"/1", "https://"+host+"/user-attachments/assets/huge", limit))] = sandbox.Result{
		ExitCode: curlFileTooLarge, Output: "curl: (63) Maximum file size exceeded",
	}
	f.out = map[string][]byte{issueImagesDir + "/2": pngImage(t)}

	d := &fakeAgent{results: []driver.Result{answered(`{"verdict":"pass","trigger":""}`)}}
	r := f.workRunner(d)
	r.forge = client

	c := screenConfig()
	c.Repo.URL, c.Images = url, true
	c.Issue.Repo, c.Issue.ID = host+"/4242", 9001

	res, err := r.Screen(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, engine.ScreenPass, res.Outcome, "a screenshot over the limit ends in a verdict, not in a retry that cannot finish")
	assert.Equal(t, 1, res.LeftOut)
	require.Len(t, res.Images, 1)
	require.Len(t, d.specs, 1)
	assert.Len(t, d.specs[0].Images, 1, "the session screens the image that fits")
}
