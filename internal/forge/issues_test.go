package forge

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var issueSince = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

// issueItem is an issue as the list answers it; pr makes it a pull request.
func issueItem(id int64, number int, created time.Time, pr bool) map[string]any {
	it := map[string]any{
		"id": id, "number": number, "html_url": "https://github.com/o/n/issues/" + strconv.Itoa(number),
		"title": "Issue", "body": "Body", "created_at": created.Format(time.RFC3339),
	}
	if pr {
		it["pull_request"] = map[string]any{"url": "https://api.github.com/repos/o/n/pulls/1"}
	}

	return it
}

func TestNewIssuesKeepsOnlyIssuesCreatedAfterSince(t *testing.T) {
	var repoReads, listReads atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/n", func(w http.ResponseWriter, _ *http.Request) {
		repoReads.Add(1)

		_, _ = w.Write([]byte(`{"id": 4242}`))
	})
	mux.HandleFunc("GET /repos/o/n/issues", func(w http.ResponseWriter, r *http.Request) {
		listReads.Add(1)

		q := r.URL.Query()
		assert.Equal(t, "open", q.Get("state"))
		assert.Equal(t, "created", q.Get("sort"))
		assert.Equal(t, "desc", q.Get("direction"))
		assert.Equal(t, issueSince.Format(time.RFC3339), q.Get("since"))

		if q.Get("page") == "" {
			q.Set("page", "2")
			w.Header().Set("Link", `<https://api.github.com/repos/o/n/issues?`+q.Encode()+`>; rel="next"`)
			_ = json.NewEncoder(w).Encode([]any{
				issueItem(3, 3, issueSince.Add(3*time.Hour), false),
				issueItem(2, 2, issueSince.Add(2*time.Hour), true), // a pull request
			})

			return
		}

		_ = json.NewEncoder(w).Encode([]any{
			issueItem(1, 1, issueSince.Add(time.Hour), false),
			// An older issue a recent edit or reopen lists: it ends the listing.
			issueItem(9, 9, issueSince.Add(-time.Hour), false),
			issueItem(8, 8, issueSince, false),
		})
	})

	c := newTestClient(t, nil, "api.github.com", mux, nil)

	issues, err := c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince)
	require.NoError(t, err)

	require.Len(t, issues, 2)
	assert.Equal(t, int64(1), issues[0].ID, "oldest first")
	assert.Equal(t, int64(3), issues[1].ID)
	assert.Equal(t, "github.com/4242", issues[0].Repo)
	assert.Equal(t, 1, issues[0].Number)
	assert.Equal(t, "Issue", issues[0].Title)
	assert.Equal(t, "Body", issues[0].Body)
	assert.True(t, issues[0].CreatedAt.Equal(issueSince.Add(time.Hour)))

	_, err = c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince)
	require.NoError(t, err)
	assert.Equal(t, int32(1), repoReads.Load(), "the repository's identity is read once")
}

func TestIssueImagesAreTheIssuesAttachments(t *testing.T) {
	var reads atomic.Int32

	html := `<p>See <img src="https://private-user-images.githubusercontent.com/1/2-abc.png?jwt=x&amp;y=1" alt="a"></p>` +
		`<p><img alt="b" src="https://github.com/user-attachments/assets/3f2"></p>` +
		`<p><img src="https://camo.githubusercontent.com/abc" data-canonical-src="https://evil.example/t.png"></p>` +
		`<p><img src="https://evil.example/x.png"></p>` +
		`<p><img src="http://user-images.githubusercontent.com/old.png"></p>` +
		`<p><img src="https://user-images.githubusercontent.com/old.png"></p>` +
		`<p><img src="https://github.com/user-attachments/assets/3f2"></p>`

	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/n", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id": 4242}`))
	})
	mux.HandleFunc("GET /repos/o/n/issues/7", func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		assert.Equal(t, "application/vnd.github.full+json", r.Header.Get("Accept"))
		assert.Empty(t, r.Header.Get("If-None-Match"), "signed addresses expire, so no cached answer is used")

		w.Header().Set("ETag", `"same"`)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 9001, "number": 7, "body": "", "body_html": html})
	})

	c := newTestClient(t, nil, "api.github.com", mux, nil)

	for range 2 {
		set, err := c.IssueImages(t.Context(), testRepo, Access{Token: testToken}, 7)
		require.NoError(t, err)
		assert.Equal(t, "github.com/4242", set.Repo, "the repository it read, by its identity")
		assert.Equal(t, int64(9001), set.ID, "the issue it read, by its id")
		assert.Equal(t, []string{
			"https://private-user-images.githubusercontent.com/1/2-abc.png?jwt=x&y=1",
			"https://github.com/user-attachments/assets/3f2",
			"https://user-images.githubusercontent.com/old.png",
		}, set.Images)
	}

	assert.Equal(t, int32(2), reads.Load())
}

func TestImageHostsAreGitHubsAttachmentHosts(t *testing.T) {
	assert.Equal(t, []string{"github.com", "*.githubusercontent.com", "github-production-user-asset-6210df.s3.amazonaws.com"}, ImageHosts(testRepo))
	assert.Equal(t, []string{"ghe.example", "*.ghe.example"}, ImageHosts(fakeRepo))
}
