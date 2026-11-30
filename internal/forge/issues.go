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
// the cutoff among the entries it read, and the page the next look starts at.
type IssueList struct {
	Issues []Issue
	Next   int
}

type issueJSON struct {
	ID          int64           `json:"id"`
	Number      int             `json:"number"`
	HTMLURL     string          `json:"html_url"`
	Title       string          `json:"title"`
	Body        string          `json:"body"`
	BodyHTML    string          `json:"body_html"`
	CreatedAt   time.Time       `json:"created_at"`
	PullRequest *map[string]any `json:"pull_request"`
}

// NewIssues reads r's issues and pull requests, open or closed, that were
// updated at or after cutoff, in the order they were created, from page, at
// most 1000 of them, and gives the issues among them created after cutoff, in
// that order, with the page the next look starts at. An issue created before
// cutoff is left out whatever happened to it after, so an edit or a reopen
// never brings an older issue in, and so is every pull request, which the API
// lists as an issue.
//
// The order is by creation, which no update changes: an update moves no entry
// of the listing, a newly filed issue joins at its end, and an older issue
// that an update brings into it joins ahead of every newer one, so the
// entries a look has not read yet only ever move on. The next look starts on
// the last page this one read, so it also reads what joined at the end of that
// page; a look that found its page empty, as after entries left the listing
// by a deletion or a transfer, has the next start a page earlier.
func (c *Client) NewIssues(ctx context.Context, r Repo, a Access, cutoff time.Time, page int) (IssueList, error) {
	token, err := c.Token(ctx, r, a, ForIssues)
	if err != nil {
		return IssueList{}, err
	}

	repo, err := c.identity(ctx, r, token)
	if err != nil {
		return IssueList{}, err
	}

	start := max(page, 1)
	q := url.Values{
		"state": {"all"}, "sort": {"created"}, "direction": {"asc"}, "per_page": {"100"},
		"since": {cutoff.UTC().Format(time.RFC3339)},
	}

	if start > 1 {
		q.Set("page", strconv.Itoa(start))
	}

	addr := r.restURL() + r.path() + "/issues?" + q.Encode()

	var (
		out   IssueList
		pages int
		read  bool
	)

	for ; pages < maxIssuePages && addr != ""; pages++ {
		var items []issueJSON

		if addr, err = c.page(ctx, token, addr, &items); err != nil {
			return IssueList{}, err
		}

		for _, it := range items {
			read = true

			if it.PullRequest == nil && it.CreatedAt.After(cutoff) {
				out.Issues = append(out.Issues, Issue{
					Repo: repo, ID: it.ID, Number: it.Number, URL: it.HTMLURL, Title: it.Title, Body: it.Body, CreatedAt: it.CreatedAt,
				})
			}
		}
	}

	out.Next = start + pages - 1
	if !read {
		out.Next = max(start-1, 1)
	}

	return out, nil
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
