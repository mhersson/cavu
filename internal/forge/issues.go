package forge

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// maxIssuePages bounds one look for new issues at 1000 of the repository's
	// issues and pull requests; the next look goes on where it stopped.
	maxIssuePages = 10
	// MaxIssueImages is the most images of one issue CAVU fetches.
	MaxIssueImages = 10
)

// Issue is an issue of a repository, open or closed, as CAVU takes it in.
type Issue struct {
	Repo      string // the repository's identity: its host and the forge's id for it
	ID        int64  // the forge's id for the issue, which an edit or a reopen keeps
	Number    int
	URL       string
	Title     string
	Body      string
	CreatedAt time.Time
}

// IssueList is one look's part of a repository's issues: those created after
// the cutoff among the entries it read, and where the next look starts.
type IssueList struct {
	Issues []Issue
	Next   IssuePlace
}

// IssuePlace is where a look starts: at Page, from 1, of the listing of the
// entries updated at or after Since, the least recently updated first.
type IssuePlace struct {
	Since time.Time
	Page  int
}

type issueJSON struct {
	ID          int64           `json:"id"`
	Number      int             `json:"number"`
	HTMLURL     string          `json:"html_url"`
	Title       string          `json:"title"`
	Body        string          `json:"body"`
	BodyHTML    string          `json:"body_html"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	PullRequest *map[string]any `json:"pull_request"`
}

// NewIssues reads r's issues and pull requests, open or closed, at the place
// at, at most 1000 of them, and gives the issues among them created after
// cutoff, in their order, with where the next look starts. An issue created
// after cutoff has been updated after it too, so a look from cutoff, and each
// next one from where the last left off, misses none however many there are.
// An issue created before cutoff is left out whatever happened to it after, so
// an edit or a reopen never brings an older issue in, and so is every pull
// request, which the API lists as an issue.
//
// The listing's since is to the second. A look that read past at.Since's
// second has the next start a second before the last update it read. One whose
// every entry was updated in at.Since's second, as after a bulk change of more
// entries than a look reads, has the next go on through that second's pages
// from the last page it read, since an entry read before that an update moved
// on shifts the rest back a place. The second is left only once a look reads
// past it.
func (c *Client) NewIssues(ctx context.Context, r Repo, a Access, cutoff time.Time, at IssuePlace) (IssueList, error) {
	token, err := c.Token(ctx, r, a, ForIssues)
	if err != nil {
		return IssueList{}, err
	}

	repo, err := c.identity(ctx, r, token)
	if err != nil {
		return IssueList{}, err
	}

	start := max(at.Page, 1)
	q := url.Values{
		"state": {"all"}, "sort": {"updated"}, "direction": {"asc"}, "per_page": {"100"},
		"since": {at.Since.UTC().Format(time.RFC3339)},
	}

	if start > 1 {
		q.Set("page", strconv.Itoa(start))
	}

	addr := r.restURL() + r.path() + "/issues?" + q.Encode()

	var (
		out   IssueList
		last  time.Time // the update of the last entry read
		pages int
		read  bool
	)

	for ; pages < maxIssuePages && addr != ""; pages++ {
		var items []issueJSON

		if addr, err = c.page(ctx, token, addr, &items); err != nil {
			return IssueList{}, err
		}

		for _, it := range items {
			last, read = it.UpdatedAt, true

			if it.PullRequest == nil && it.CreatedAt.After(cutoff) {
				out.Issues = append(out.Issues, Issue{
					Repo: repo, ID: it.ID, Number: it.Number, URL: it.HTMLURL, Title: it.Title, Body: it.Body, CreatedAt: it.CreatedAt,
				})
			}
		}
	}

	out.Next = nextPlace(at.Since, start, pages, read, last)

	return out, nil
}

// nextPlace is where the look after one at page start of the listing since
// starts, once it read pages pages of it, the last entry it read updated at
// last.
func nextPlace(since time.Time, start, pages int, read bool, last time.Time) IssuePlace {
	back := last.Add(-time.Second)

	switch {
	case !read:
		// Nothing there, as when updates moved every entry past the page: the listing again from its start.
		return IssuePlace{Since: since, Page: 1}
	case back.After(since):
		// Past since's second: on from just before the last update read.
		return IssuePlace{Since: back, Page: 1}
	}

	// Every entry read is in since's second: on through its pages, from the last read.
	return IssuePlace{Since: since, Page: start + pages - 1}
}

// identity is r's host and the forge's id for r, which a rename or a transfer
// keeps. It is read once per repository and client.
func (c *Client) identity(ctx context.Context, r Repo, token string) (string, error) {
	c.mu.Lock()
	id, ok := c.repoIDs[r]
	c.mu.Unlock()

	if ok {
		return id, nil
	}

	resp, err := c.rest(ctx, r, token, http.MethodGet, r.path(), nil)
	if err != nil {
		return "", err
	}

	var repo struct {
		ID int64 `json:"id"`
	}

	if err := resp.decode(&repo); err != nil {
		return "", err
	}

	if repo.ID == 0 {
		return "", fmt.Errorf("%s: the answer has no repository id", resp.op)
	}

	id = r.Host + "/" + strconv.FormatInt(repo.ID, 10)

	c.mu.Lock()
	c.repoIDs[r] = id
	c.mu.Unlock()

	return id, nil
}

// imgSrc finds the address of each image of an issue's rendered body.
var imgSrc = regexp.MustCompile(`(?i)<img\s[^>]*?\bsrc="([^"]*)"`)

// IssueImageSet is an issue as IssueImages reads it: the repository's identity
// and the issue's id, which tell whether it is the issue a caller means, and
// the addresses of its images.
type IssueImageSet struct {
	Repo   string
	ID     int64
	Images []string
}

// IssueImages reads the issue with number on r: its repository's identity, its
// id, and the addresses of the images uploaded to it, in the order its body
// shows them now, at most MaxIssueImages. They are read from the body GitHub
// renders, whose addresses of a private repository's images are signed and
// expire minutes later, so this reads past the cache. An image the body links
// from anywhere else is left out.
func (c *Client) IssueImages(ctx context.Context, r Repo, a Access, number int) (IssueImageSet, error) {
	token, err := c.Token(ctx, r, a, ForIssues)
	if err != nil {
		return IssueImageSet{}, err
	}

	repo, err := c.identity(ctx, r, token)
	if err != nil {
		return IssueImageSet{}, err
	}

	req, err := c.newRequest(ctx, http.MethodGet, r.restURL()+r.path()+"/issues/"+strconv.Itoa(number), token, nil)
	if err != nil {
		return IssueImageSet{}, err
	}

	req.Header.Set("Accept", "application/vnd.github.full+json")
	req.Header.Set("Cache-Control", "no-store")

	resp, err := c.do(req)
	if err != nil {
		return IssueImageSet{}, err
	}

	var it issueJSON
	if err := resp.decode(&it); err != nil {
		return IssueImageSet{}, err
	}

	var out []string

	for _, m := range imgSrc.FindAllStringSubmatch(it.BodyHTML, -1) {
		src := html.UnescapeString(m[1])
		if attachment(r, src) && !slices.Contains(out, src) {
			out = append(out, src)
		}

		if len(out) == MaxIssueImages {
			break
		}
	}

	return IssueImageSet{Repo: repo, ID: it.ID, Images: out}, nil
}

// attachment reports whether src is an image uploaded to an issue of r, on a
// host where GitHub keeps such images.
func attachment(r Repo, src string) bool {
	u, err := url.Parse(src)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}

	host := strings.ToLower(u.Host)

	switch {
	case host == r.Host:
		return strings.HasPrefix(u.Path, "/user-attachments/")
	case r.Host == "github.com":
		return host == "user-images.githubusercontent.com" || host == "private-user-images.githubusercontent.com"
	default:
		return host == "media."+r.Host
	}
}

// ImageHosts are the hosts a fetch of r's issues' images may reach, the
// redirects of an attachment's address included.
func ImageHosts(r Repo) []string {
	if r.Host == "github.com" {
		return []string{"github.com", "*.githubusercontent.com", "github-production-user-asset-6210df.s3.amazonaws.com"}
	}

	return []string{r.Host, "*." + r.Host}
}
