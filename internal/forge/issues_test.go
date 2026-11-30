package forge

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var issueSince = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

// listed is a repository's issues and pull requests as GitHub lists them by
// update, oldest first: it keeps those updated at or after the query's since,
// pages them a hundred at a time, and links the next page.
type listed struct {
	t     *testing.T
	items []map[string]any // by update, oldest first
	reads atomic.Int32
}

func (l *listed) add(id int64, created, updated time.Time, state string, pr bool) {
	it := map[string]any{
		"id": id, "number": int(id), "html_url": "https://github.com/o/n/issues/" + strconv.FormatInt(id, 10), "state": state,
		"title": "Issue", "body": "Body", "created_at": created.Format(time.RFC3339), "updated_at": updated.Format(time.RFC3339),
	}
	if pr {
		it["pull_request"] = map[string]any{"url": "https://api.github.com/repos/o/n/pulls/1"}
	}

	l.items = append(l.items, it)
}

func (l *listed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.reads.Add(1)

	q := r.URL.Query()
	assert.Equal(l.t, "all", q.Get("state"), "closed issues count as open ones do")
	assert.Equal(l.t, "updated", q.Get("sort"))
	assert.Equal(l.t, "asc", q.Get("direction"))

	since, err := time.Parse(time.RFC3339, q.Get("since"))
	if !assert.NoError(l.t, err) {
		w.WriteHeader(http.StatusBadRequest)

		return
	}

	var kept []map[string]any

	for _, it := range l.items {
		if at, _ := time.Parse(time.RFC3339, it["updated_at"].(string)); !at.Before(since) { //nolint:forcetypeassert // set by add
			kept = append(kept, it)
		}
	}

	page, _ := strconv.Atoi(cmp.Or(q.Get("page"), "1"))
	from, to := min((page-1)*100, len(kept)), min(page*100, len(kept))

	if to < len(kept) {
		q.Set("page", strconv.Itoa(page+1))
		w.Header().Set("Link", `<https://api.github.com/repos/o/n/issues?`+q.Encode()+`>; rel="next"`)
	}

	_ = json.NewEncoder(w).Encode(kept[from:to])
}

func newIssueClient(t *testing.T, l *listed) (*Client, *atomic.Int32) {
	t.Helper()

	var repoReads atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/o/n", func(w http.ResponseWriter, _ *http.Request) {
		repoReads.Add(1)

		_, _ = w.Write([]byte(`{"id": 4242}`))
	})
	mux.Handle("GET /repos/o/n/issues", l)

	return newTestClient(t, nil, "api.github.com", mux, nil), &repoReads
}

func ids(issues []Issue) []int64 {
	out := make([]int64, len(issues))
	for i, is := range issues {
		out[i] = is.ID
	}

	return out
}

func TestNewIssuesKeepsOnlyIssuesCreatedAfterTheCutoff(t *testing.T) {
	l := &listed{t: t}
	at := func(minutes int) time.Time { return issueSince.Add(time.Duration(minutes) * time.Minute) }

	l.add(9, at(-60), at(-30), "open", false) // older and not updated since: not listed
	l.add(1, at(-60), at(1), "open", false)   // older, edited or reopened since
	l.add(2, at(2), at(2), "open", false)
	l.add(3, at(3), at(3), "open", true) // a pull request
	l.add(4, at(4), at(5), "closed", false)
	l.add(5, issueSince, at(6), "open", false) // created at the cutoff itself

	c, repoReads := newIssueClient(t, l)

	list, err := c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince, IssuePlace{Since: issueSince})
	require.NoError(t, err)

	assert.Equal(t, []int64{2, 4}, ids(list.Issues), "new issues, the one closed before the look too, least recently updated first")
	assert.Equal(t, "github.com/4242", list.Issues[0].Repo)
	assert.Equal(t, 2, list.Issues[0].Number)
	assert.True(t, list.Issues[0].CreatedAt.Equal(at(2)))
	assert.Equal(t, IssuePlace{Since: at(6).Add(-time.Second), Page: 1}, list.Next, "the next look starts a second before the newest update read")

	_, err = c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince, list.Next)
	require.NoError(t, err)
	assert.Equal(t, int32(1), repoReads.Load(), "the repository's identity is read once")
}

func TestNewIssuesFinishesABacklogOverLooks(t *testing.T) {
	l := &listed{t: t}

	// A thousand entries updated since the cutoff, older issues and pull
	// requests alike, then on the eleventh page an issue filed after it.
	for i := range int64(1000) {
		updated := issueSince.Add(time.Duration(i+1) * time.Second)
		l.add(i+100, issueSince.Add(-time.Hour), updated, "open", i%3 == 0)
	}

	l.add(7, issueSince.Add(time.Hour), issueSince.Add(2*time.Hour), "open", false)

	c, _ := newIssueClient(t, l)

	first, err := c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince, IssuePlace{Since: issueSince})
	require.NoError(t, err)
	assert.Empty(t, first.Issues)
	assert.Equal(t, int32(10), l.reads.Load(), "ten pages at most")

	second, err := c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince, first.Next)
	require.NoError(t, err)
	assert.Equal(t, []int64{7}, ids(second.Issues), "the next look reaches the issue on page eleven")
}

func TestNewIssuesGoesOnThroughASecondOfMoreUpdatesThanALookReads(t *testing.T) {
	l := &listed{t: t}
	tied := issueSince.Add(time.Hour)
	later := tied.Add(time.Minute)

	// A bulk change: 1,001 entries updated in one second, older issues and
	// pull requests first, then an issue filed after the cutoff; then one more
	// issue filed and updated a minute later.
	for i := range int64(1000) {
		l.add(1000+i, issueSince.Add(-time.Hour), tied, "open", i%2 == 0)
	}

	l.add(2000, issueSince.Add(time.Minute), tied, "open", false)
	l.add(3000, later, later, "open", false)

	place := IssuePlace{Since: issueSince}
	found := map[int64]bool{}

	for look := range 5 {
		// Each look is a client of its own, as after a restart: only the place carries over.
		c, _ := newIssueClient(t, l)
		before := l.reads.Load()

		list, err := c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince, place)
		require.NoError(t, err)
		assert.LessOrEqual(t, l.reads.Load()-before, int32(maxIssuePages), "look %d reads ten pages at most", look+1)

		for _, is := range list.Issues {
			found[is.ID] = true
		}

		raw, err := json.Marshal(list.Next)
		require.NoError(t, err)

		place = IssuePlace{}
		require.NoError(t, json.Unmarshal(raw, &place))
	}

	assert.Equal(t, map[int64]bool{2000: true, 3000: true}, found, "the issue past the first thousand of the second, and the later one, come in")
	assert.True(t, place.Since.After(tied), "the looks leave the second once its pages are read")
}

func TestNewIssuesLosesNoEntryAnUpdateShiftsBack(t *testing.T) {
	l := &listed{t: t}
	tied := issueSince.Add(time.Hour)

	for i := range int64(1000) {
		l.add(1000+i, issueSince.Add(-time.Hour), tied, "open", false)
	}

	l.add(2000, issueSince.Add(time.Minute), tied, "open", false)

	c, _ := newIssueClient(t, l)
	place := IssuePlace{Since: issueSince}

	for range 2 {
		list, err := c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince, place)
		require.NoError(t, err)
		require.Empty(t, list.Issues)

		place = list.Next
	}

	// An entry read already is updated: it moves to the end, and the issue
	// that was first on page eleven is last on page ten.
	moved := l.items[5]
	moved["updated_at"] = tied.Add(time.Hour).Format(time.RFC3339)
	l.items = append(slices.Delete(l.items, 5, 6), moved)

	list, err := c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince, place)
	require.NoError(t, err)
	assert.Equal(t, []int64{2000}, ids(list.Issues))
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
