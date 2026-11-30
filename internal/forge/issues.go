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
// the cutoff among the entries it read, and where the next look goes on.
type IssueList struct {
	Issues []Issue
	Next   time.Time // the newest update of the entries read; zero when it read none
	More   bool      // entries updated later remain beyond the look's bound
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

// NewIssues reads r's issues and pull requests, open or closed, updated at or
// after from, the least recently updated first, at most 1000 of them, and
// gives the issues among them created after cutoff, in that order. An issue
// created after cutoff has been updated after it too, so a look from cutoff,
// and each next one from where the last stopped, misses none however many
// there are. An issue created before cutoff is left out whatever happened to
// it after, so an edit or a reopen never brings an older issue in, and so is
// every pull request, which the API lists as an issue.
func (c *Client) NewIssues(ctx context.Context, r Repo, a Access, cutoff, from time.Time) (IssueList, error) {
	token, err := c.Token(ctx, r, a, ForIssues)
	if err != nil {
		return IssueList{}, err
	}

	repo, err := c.identity(ctx, r, token)
	if err != nil {
		return IssueList{}, err
	}

	q := url.Values{
		"state": {"all"}, "sort": {"updated"}, "direction": {"asc"}, "per_page": {"100"},
		"since": {from.UTC().Format(time.RFC3339)},
	}
	addr := r.restURL() + r.path() + "/issues?" + q.Encode()

	var out IssueList

	for page := 0; page < maxIssuePages && addr != ""; page++ {
		var items []issueJSON

		if addr, err = c.page(ctx, token, addr, &items); err != nil {
			return IssueList{}, err
		}

		for _, it := range items {
			out.Next = it.UpdatedAt

			if it.PullRequest == nil && it.CreatedAt.After(cutoff) {
				out.Issues = append(out.Issues, Issue{
					Repo: repo, ID: it.ID, Number: it.Number, URL: it.HTMLURL, Title: it.Title, Body: it.Body, CreatedAt: it.CreatedAt,
				})
			}
		}
	}

	out.More = addr != ""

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
