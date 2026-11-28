package forge

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/testkit/forgefake"
)

const pullsPath = "/api/v3/repos/o/n/pulls"

func TestOpenPROpensADraft(t *testing.T) {
	bare, _ := newBareRepo(t)
	f, c := newFake(t, bare, nil)

	pr := openPR(t, c)

	assert.Equal(t, 1, pr.Number)
	assert.Contains(t, pr.URL, "/o/n/pull/1")
	assert.Equal(t, []forgefake.Pull{{
		Number: 1, NodeID: pr.NodeID, Title: "T", Body: "B", Base: "main", Head: "cavu/x", Draft: true, State: "open",
	}}, f.Pulls())
}

func TestOpenPRFindsTheBranchsPullRequest(t *testing.T) {
	bare, _ := newBareRepo(t)
	f, c := newFake(t, bare, nil)

	other, err := c.OpenPR(t.Context(), fakeRepo, fakeAccess, NewPR{Title: "Y", Base: "main", Head: "cavu/y"})
	require.NoError(t, err)

	first := openPR(t, c)
	assert.NotEqual(t, other.Number, first.Number, "another branch's pull request")

	again := openPR(t, c)
	assert.Equal(t, first, again)
	assert.Len(t, f.Pulls(), 2)
	assert.Equal(t, 2, sent(f, http.MethodPost, pullsPath))

	f.Close(first.Number)

	reopened := openPR(t, c)
	assert.Equal(t, 3, reopened.Number, "a closed pull request is not the branch's")
}

func TestOpenPRWithoutDrafts(t *testing.T) {
	bare, _ := newBareRepo(t)

	t.Run("opens one that is ready", func(t *testing.T) {
		f, c := newFake(t, bare, nil)
		f.NoDrafts()

		pr := openPR(t, c)

		pulls := f.Pulls()
		require.Len(t, pulls, 1)
		assert.Equal(t, pr.NodeID, pulls[0].NodeID)
		assert.False(t, pulls[0].Draft)
		assert.Equal(t, 2, sent(f, http.MethodPost, pullsPath))
	})

	t.Run("another refusal is returned", func(t *testing.T) {
		f, c := newFake(t, bare, nil)

		_, err := c.OpenPR(t.Context(), fakeRepo, fakeAccess, NewPR{Title: "T", Base: "main", Head: "cavu/missing"})

		he, ok := errors.AsType[*httpError](err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, http.StatusUnprocessableEntity, he.status)
		assert.Empty(t, f.Pulls())
		assert.Equal(t, 2, sent(f, http.MethodPost, pullsPath))
	})
}

func TestReadyTwice(t *testing.T) {
	bare, _ := newBareRepo(t)
	f, c := newFake(t, bare, nil)
	pr := openPR(t, c)

	require.NoError(t, c.Ready(t.Context(), fakeRepo, fakeAccess, pr.NodeID))
	assert.False(t, f.Pulls()[0].Draft)

	require.NoError(t, c.Ready(t.Context(), fakeRepo, fakeAccess, pr.NodeID))
	assert.Equal(t, []string{"Draft", "Ready", "Draft"}, operations(f), "a ready one is only asked")
}

func TestCommentIsPosted(t *testing.T) {
	bare, _ := newBareRepo(t)
	f, c := newFake(t, bare, nil)
	openPR(t, c)

	second, err := c.OpenPR(t.Context(), fakeRepo, fakeAccess, NewPR{Title: "Y", Base: "main", Head: "cavu/y"})
	require.NoError(t, err)

	require.NoError(t, c.Comment(t.Context(), fakeRepo, fakeAccess, second.Number, "Done."))
	assert.Equal(t, []string{"Done."}, f.Comments(second.Number))
	assert.Empty(t, f.Comments(1))

	f.Fail(1)

	err = c.Comment(t.Context(), fakeRepo, fakeAccess, second.Number, "Again.")
	he, ok := errors.AsType[*httpError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, http.StatusBadGateway, he.status)
	assert.Contains(t, err.Error(), "https://ghe.example/api/v3/repos/o/n/issues/2/comments")
	assert.Equal(t, []string{"Done."}, f.Comments(second.Number))
}

func TestEditBodyKeepsTheTitle(t *testing.T) {
	bare, _ := newBareRepo(t)
	f, c := newFake(t, bare, nil)
	pr := openPR(t, c)

	for range 2 {
		require.NoError(t, c.EditBody(t.Context(), fakeRepo, fakeAccess, pr.Number, "Holds tasks 1 to 3 of 10."))
	}

	assert.Equal(t, []forgefake.Pull{{
		Number: 1, NodeID: pr.NodeID, Title: "T", Body: "Holds tasks 1 to 3 of 10.", Base: "main", Head: "cavu/x", Draft: true, State: "open",
	}}, f.Pulls())
	assert.Equal(t, 2, sent(f, http.MethodPatch, pullsPath+"/1"))

	// The test's transport fails any request to a host but the API's.
	for _, req := range f.Requests() {
		assert.Equal(t, "Bearer "+testToken, req.Header.Get("Authorization"), req.Path)
	}
}

func TestEditBodyNamesARefusalForSize(t *testing.T) {
	bare, _ := newBareRepo(t)
	long := strings.Repeat("é", maxBodyChars+1)

	t.Run("refused", func(t *testing.T) {
		f, c := newFake(t, bare, nil)
		openPR(t, c)

		err := c.EditBody(t.Context(), fakeRepo, fakeAccess, 1, long)
		require.ErrorIs(t, err, ErrBodyTooLong)
		assert.Equal(t, "B", f.Pulls()[0].Body)

		require.NoError(t, c.EditBody(t.Context(), fakeRepo, fakeAccess, 1, long[:len(long)-len("é")]), "at the limit")
	})

	t.Run("another refusal", func(t *testing.T) {
		f, c := newFake(t, bare, nil)
		openPR(t, c)
		f.Fail(1)

		err := c.EditBody(t.Context(), fakeRepo, fakeAccess, 1, long)
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrBodyTooLong)
	})

	t.Run("a 422 for a body within the limit", func(t *testing.T) {
		spammed := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
		})
		c := newTestClient(t, nil, fakeRepo.Host, spammed, nil)

		err := c.EditBody(t.Context(), fakeRepo, fakeAccess, 1, "Short.")
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrBodyTooLong)
	})
}

func TestObserveStates(t *testing.T) {
	bare, head := newBareRepo(t)

	tests := []struct {
		name     string
		script   func(f *forgefake.Fake)
		state    string
		conflict bool
	}{
		{"open", func(f *forgefake.Fake) { f.Conflict(1, false) }, "open", false},
		{"merged", func(f *forgefake.Fake) { f.Merge(1) }, "merged", false},
		{"closed", func(f *forgefake.Fake) { f.Close(1) }, "closed", false},
		{"a conflict", func(f *forgefake.Fake) { f.Conflict(1, true) }, "open", true},
		{"not yet known", func(*forgefake.Fake) {}, "open", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFake(t, bare, nil)
			openPR(t, c)
			tc.script(f)

			o, err := c.Observe(t.Context(), fakeRepo, fakeAccess, Query{Number: 1})
			require.NoError(t, err)
			assert.Equal(t, tc.state, o.State)
			assert.Equal(t, tc.conflict, o.Conflict)
			assert.True(t, o.Draft)
			assert.Equal(t, head, o.Head)
		})
	}
}

func TestObserveReportsAForgeError(t *testing.T) {
	bare, _ := newBareRepo(t)
	f, c := newFake(t, bare, nil)
	openPR(t, c)

	f.Fail(1)

	_, err := c.Observe(t.Context(), fakeRepo, fakeAccess, Query{Number: 1})
	he, ok := errors.AsType[*httpError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, http.StatusBadGateway, he.status)

	f.Limit(testClock)

	_, err = c.Observe(t.Context(), fakeRepo, fakeAccess, Query{Number: 1})
	require.ErrorIs(t, err, ErrRateLimited)
}
