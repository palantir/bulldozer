// Copyright 2026 Palantir Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package pull

import (
	"context"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func openPullRequestsPage(page int) any {
	return mock.MatchedBy(func(opts *github.PullRequestListOptions) bool {
		return opts.State == "open" && opts.Head == "" && opts.Base == "" && opts.Page == page
	})
}

func TestForkPullRequestCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		client := new(MockGitHubClient)
		cache := NewForkPullRequestCache(time.Minute)
		fork1 := newForkPullRequest(1, "open", "a")
		fork3 := newForkPullRequest(3, "open", "b")

		client.On("List", ctx, "owner", "repo", openPullRequestsPage(0)).Return([]*github.PullRequest{fork1, newPullRequest("open", "b")}, &github.Response{NextPage: 2}, nil).Once()
		client.On("List", ctx, "owner", "repo", openPullRequestsPage(2)).Return([]*github.PullRequest{fork3, fork1}, &github.Response{}, nil).Once()
		client.On("Get", ctx, "owner", "repo", 3).Return(fork3, &github.Response{}, nil).Once()
		client.On("Get", ctx, "owner", "repo", 1).Return(fork1, &github.Response{}, nil).Once()

		prs, err := cache.GetOpenPullRequests(ctx, client, "owner", "repo", "b")
		require.NoError(t, err)
		assert.Equal(t, []*github.PullRequest{fork3}, prs)

		prs, err = cache.GetOpenPullRequests(ctx, client, "owner", "repo", "a")
		require.NoError(t, err)
		assert.Equal(t, []*github.PullRequest{fork1}, prs)

		prs, err = cache.GetOpenPullRequests(ctx, client, "OWNER", "REPO", "c")
		require.NoError(t, err)
		assert.Empty(t, prs)
		client.AssertExpectations(t)

		time.Sleep(time.Minute)
		client.On("List", ctx, "owner", "repo", openPullRequestsPage(0)).Return([]*github.PullRequest{}, &github.Response{}, nil).Once()

		prs, err = cache.GetOpenPullRequests(ctx, client, "owner", "repo", "b")
		require.NoError(t, err)
		assert.Empty(t, prs)
		client.AssertExpectations(t)
	})
}

func TestForkPullRequestCacheReturnsOnlyCurrentPullRequests(t *testing.T) {
	ctx := context.Background()
	client := new(MockGitHubClient)
	cache := NewForkPullRequestCache(time.Minute)

	client.On("List", ctx, "owner", "repo", openPullRequestsPage(0)).Return([]*github.PullRequest{
		newForkPullRequest(1, "open", "sha"),
		newForkPullRequest(2, "open", "sha"),
	}, &github.Response{}, nil).Once()
	client.On("Get", ctx, "owner", "repo", 1).Return(newForkPullRequest(1, "closed", "sha"), &github.Response{}, nil).Once()
	client.On("Get", ctx, "owner", "repo", 2).Return(newForkPullRequest(2, "open", "new"), &github.Response{}, nil).Once()

	prs, err := cache.GetOpenPullRequests(ctx, client, "owner", "repo", "sha")
	require.NoError(t, err)
	assert.Empty(t, prs)
	client.AssertExpectations(t)
}

func TestForkPullRequestCacheInvalidate(t *testing.T) {
	ctx := context.Background()
	client := new(MockGitHubClient)
	cache := NewForkPullRequestCache(time.Minute)

	client.On("List", ctx, "owner", "repo", openPullRequestsPage(0)).Return([]*github.PullRequest{}, &github.Response{}, nil).Twice()

	_, err := cache.GetOpenPullRequests(ctx, client, "owner", "repo", "sha")
	require.NoError(t, err)

	cache.Invalidate("owner", "other")
	_, err = cache.GetOpenPullRequests(ctx, client, "owner", "repo", "sha")
	require.NoError(t, err)

	cache.Invalidate("Owner", "Repo")
	_, err = cache.GetOpenPullRequests(ctx, client, "owner", "repo", "sha")
	require.NoError(t, err)

	client.AssertExpectations(t)
}

func TestForkPullRequestCacheErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("list", func(t *testing.T) {
		client := new(MockGitHubClient)
		cache := NewForkPullRequestCache(time.Minute)
		client.On("List", ctx, "owner", "repo", openPullRequestsPage(0)).Return([]*github.PullRequest{}, &github.Response{}, assert.AnError).Once()
		client.On("List", ctx, "owner", "repo", openPullRequestsPage(0)).Return([]*github.PullRequest{}, &github.Response{}, nil).Once()

		_, err := cache.GetOpenPullRequests(ctx, client, "owner", "repo", "sha")
		assert.ErrorIs(t, err, assert.AnError)

		prs, err := cache.GetOpenPullRequests(ctx, client, "owner", "repo", "sha")
		require.NoError(t, err)
		assert.Empty(t, prs)
		client.AssertExpectations(t)
	})

	t.Run("get", func(t *testing.T) {
		client := new(MockGitHubClient)
		cache := NewForkPullRequestCache(time.Minute)
		client.On("List", ctx, "owner", "repo", openPullRequestsPage(0)).Return([]*github.PullRequest{newForkPullRequest(1, "open", "sha")}, &github.Response{}, nil).Once()
		client.On("Get", ctx, "owner", "repo", 1).Return(nil, &github.Response{}, assert.AnError).Once()

		prs, err := cache.GetOpenPullRequests(ctx, client, "owner", "repo", "sha")
		assert.ErrorIs(t, err, assert.AnError)
		assert.Nil(t, prs)
		client.AssertExpectations(t)
	})
}

func TestForkPullRequestCacheListsOnceForConcurrentRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		client := new(MockGitHubClient)
		cache := NewForkPullRequestCache(time.Minute)

		client.On("List", ctx, "owner", "repo", openPullRequestsPage(0)).WaitUntil(time.After(2*time.Minute)).Return([]*github.PullRequest{}, &github.Response{}, nil).Once()

		var wg sync.WaitGroup
		for range 10 {
			wg.Go(func() {
				prs, err := cache.GetOpenPullRequests(ctx, client, "owner", "repo", "sha")
				assert.NoError(t, err)
				assert.Empty(t, prs)
			})
		}
		wg.Wait()

		client.AssertExpectations(t)
	})
}

func TestForkPullRequestCacheStopsWaitingWhenContextIsCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		client := new(MockGitHubClient)
		cache := NewForkPullRequestCache(time.Minute)
		release := make(chan time.Time)

		client.On("List", ctx, "owner", "repo", openPullRequestsPage(0)).WaitUntil(release).Return([]*github.PullRequest{}, &github.Response{}, nil).Once()

		var wg sync.WaitGroup
		wg.Go(func() {
			_, err := cache.GetOpenPullRequests(ctx, client, "owner", "repo", "sha")
			assert.NoError(t, err)
		})
		synctest.Wait()

		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := cache.GetOpenPullRequests(canceled, client, "owner", "repo", "sha")
		assert.ErrorIs(t, err, context.Canceled)

		close(release)
		wg.Wait()
		client.AssertExpectations(t)
	})
}

func TestForkPullRequestCacheRemovesExpiredRepositories(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		client := new(MockGitHubClient)
		cache := NewForkPullRequestCache(time.Minute)
		cache.maxRepositories = 2

		client.On("List", ctx, "owner", mock.Anything, openPullRequestsPage(0)).Return([]*github.PullRequest{}, &github.Response{}, nil)

		_, err := cache.GetOpenPullRequests(ctx, client, "owner", "a", "sha")
		require.NoError(t, err)
		time.Sleep(time.Minute)

		for _, repo := range []string{"b", "c"} {
			_, err := cache.GetOpenPullRequests(ctx, client, "owner", repo, "sha")
			require.NoError(t, err)
		}
		assert.ElementsMatch(t, []string{"owner/b", "owner/c"}, slices.Collect(maps.Keys(cache.repos)))
	})
}

func TestForkPullRequestCacheNil(t *testing.T) {
	ctx := context.Background()
	client := new(MockGitHubClient)
	pr := newForkPullRequest(1, "open", "sha")

	cache := NewForkPullRequestCache(-1)
	assert.Nil(t, cache)

	client.On("List", ctx, "owner", "repo", openPullRequestsPage(0)).Return([]*github.PullRequest{pr}, &github.Response{}, nil).Twice()
	client.On("Get", ctx, "owner", "repo", 1).Return(pr, &github.Response{}, nil).Twice()

	for range 2 {
		prs, err := cache.GetOpenPullRequests(ctx, client, "owner", "repo", "sha")
		require.NoError(t, err)
		assert.Equal(t, []*github.PullRequest{pr}, prs)
		cache.Invalidate("owner", "repo")
	}
	client.AssertExpectations(t)
}

func TestIsFromFork(t *testing.T) {
	repository := func(id int64) *github.Repository {
		return &github.Repository{ID: new(id)}
	}

	for name, test := range map[string]struct {
		Head     *github.Repository
		Expected bool
	}{
		"same repository":    {Head: repository(1), Expected: false},
		"fork":               {Head: repository(2), Expected: true},
		"deleted repository": {Head: nil, Expected: true},
	} {
		pr := &github.PullRequest{
			Head: &github.PullRequestBranch{Repo: test.Head},
			Base: &github.PullRequestBranch{Repo: repository(1)},
		}
		assert.Equal(t, test.Expected, IsFromFork(pr), name)
	}
}
