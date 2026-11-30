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
// creation, oldest first: it keeps those updated at or after the query's
// since, pages them a hundred at a time, and links the next page. An update
// changes an entry's update time, never its place.
type listed struct {
	t     *testing.T
	items []map[string]any // in the order they were created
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

// touch updates the entries with ids at at, as a comment or a label does.
func (l *listed) touch(at time.Time, ids ...int64) {
	for _, it := range l.items {
		if slices.Contains(ids, it["id"].(int64)) { //nolint:forcetypeassert // set by add
			it["updated_at"] = at.Format(time.RFC3339)
		}
	}
}

func (l *listed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.reads.Add(1)

	q := r.URL.Query()
	assert.Equal(l.t, "all", q.Get("state"), "closed issues count as open ones do")
	assert.Equal(l.t, "created", q.Get("sort"), "an order no update changes")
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

// looks runs n looks for new issues from page, each on a client of its own,
// as after a restart, with only the page carried over, and gives the ids of
// the issues they found and the page the next look starts at.
func looks(t *testing.T, l *listed, page, n int) (map[int64]bool, int) {
	t.Helper()

	found := map[int64]bool{}

	for look := range n {
		c, _ := newIssueClient(t, l)
		before := l.reads.Load()

		list, err := c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince, page)
		require.NoError(t, err)
		assert.LessOrEqual(t, l.reads.Load()-before, int32(maxIssuePages), "look %d reads ten pages at most", look+1)

		for _, id := range ids(list.Issues) {
			found[id] = true
		}

		page = list.Next
	}

	return found, page
}

func TestNewIssuesKeepsOnlyIssuesCreatedAfterTheCutoff(t *testing.T) {
	l := &listed{t: t}
	at := func(minutes int) time.Time { return issueSince.Add(time.Duration(minutes) * time.Minute) }

	l.add(9, at(-90), at(-30), "open", false)  // older and not updated since: not listed
	l.add(1, at(-60), at(1), "open", false)    // older, edited or reopened since
	l.add(5, issueSince, at(6), "open", false) // created at the cutoff itself
	l.add(2, at(2), at(2), "open", false)
	l.add(3, at(3), at(3), "open", true) // a pull request
	l.add(4, at(4), at(5), "closed", false)

	c, repoReads := newIssueClient(t, l)

	list, err := c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince, 1)
	require.NoError(t, err)

	assert.Equal(t, []int64{2, 4}, ids(list.Issues), "new issues, the one closed before the look too, in the order they were filed")
	assert.Equal(t, "github.com/4242", list.Issues[0].Repo)
	assert.Equal(t, 2, list.Issues[0].Number)
	assert.True(t, list.Issues[0].CreatedAt.Equal(at(2)))
	assert.Equal(t, 1, list.Next, "the next look starts on the last page read, where new issues join")

	_, err = c.NewIssues(t.Context(), testRepo, Access{Token: testToken}, issueSince, list.Next)
	require.NoError(t, err)
	assert.Equal(t, int32(1), repoReads.Load(), "the repository's identity is read once")
}

func TestNewIssuesFinishesABacklogOverLooks(t *testing.T) {
	l := &listed{t: t}

	// A thousand older issues and pull requests updated since the cutoff, then on
	// the eleventh page an issue filed after it.
	for i := range int64(1000) {
		l.add(i+100, issueSince.Add(-time.Hour), issueSince.Add(time.Duration(i+1)*time.Second), "open", i%3 == 0)
	}

	l.add(7, issueSince.Add(time.Hour), issueSince.Add(2*time.Hour), "open", false)

	found, page := looks(t, l, 1, 1)
	assert.Empty(t, found)
	assert.Equal(t, 10, page, "the first look stopped at its bound, on page ten")

	found, _ = looks(t, l, page, 1)
	assert.Equal(t, map[int64]bool{7: true}, found, "the next look reaches the issue on page eleven")
}

func TestNewIssuesMissesNoIssueThatUpdatesWouldMove(t *testing.T) {
	l := &listed{t: t}
	tied := issueSince.Add(time.Hour)
	later := tied.Add(time.Minute)

	// A bulk change: 1,001 entries updated in one second, older issues and pull
	// requests, then an issue filed after the cutoff; then one more issue filed
	// a minute later.
	for i := range int64(1000) {
		l.add(1000+i, issueSince.Add(-time.Hour), tied, "open", i%2 == 0)
	}

	l.add(2000, issueSince.Add(time.Minute), tied, "open", false)
	l.add(3000, later, later, "open", false)

	found, page := looks(t, l, 1, 1)
	assert.Empty(t, found)
	assert.Equal(t, 10, page)

	// Before the next look a bulk update touches 101 entries the first read,
	// which in an order by update would move them past the unread issue.
	touched := make([]int64, 101)
	for i := range touched {
		touched[i] = 1000 + int64(i)
	}

	l.touch(later.Add(time.Hour), touched...)

	// An older issue an update brings into the listing joins ahead of the rest.
	l.items = append([]map[string]any{}, l.items...)
	l.add(4000, issueSince.Add(-2*time.Hour), later.Add(time.Hour), "open", false)
	l.items = append(l.items[len(l.items)-1:], l.items[:len(l.items)-1]...)

	found, page = looks(t, l, page, 3)
	assert.Equal(t, map[int64]bool{2000: true, 3000: true}, found, "both issues filed after the cutoff come in, after a restart too")

	// Later looks stay at the end, where a new issue joins.
	l.add(5000, later.Add(2*time.Hour), later.Add(2*time.Hour), "open", false)

	found, _ = looks(t, l, page, 1)
	assert.True(t, found[5000], "the next look reads the last page again, where a new issue joins; an import finds the others taken in already: %v", found)
}

func TestNewIssuesStartsAPageEarlierWhenItsPageIsEmpty(t *testing.T) {
	l := &listed{t: t}

	for i := range int64(150) {
		l.add(100+i, issueSince.Add(-time.Hour), issueSince.Add(time.Minute), "open", false)
	}

	// Issues were deleted or transferred, and the listing ends on page two.
	_, page := looks(t, l, 3, 1)
	assert.Equal(t, 2, page)

	l.add(7, issueSince.Add(time.Hour), issueSince.Add(time.Hour), "open", false)

	found, _ := looks(t, l, page, 1)
	assert.Equal(t, map[int64]bool{7: true}, found)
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
