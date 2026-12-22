// Copyright 2024 Palantir Technologies, Inc.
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

// pull_test.go

package pull

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/go-baseapp/appmetrics/emitter/prometheus"
	"github.com/rcrowley/go-metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type pageTransport func(*http.Request) (*http.Response, error)

func (transport pageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func pageClient(t *testing.T, transport pageTransport) *github.Client {
	t.Helper()
	client, err := github.NewClient(github.WithTransport(transport))
	require.NoError(t, err)
	return client
}

func pageResponse(req *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}
}

type discoveryResult struct {
	prs []*github.PullRequest
	err error
}

func discover(fn func() ([]*github.PullRequest, error)) <-chan discoveryResult {
	done := make(chan discoveryResult, 1)
	go func() {
		prs, err := fn()
		done <- discoveryResult{prs, err}
	}()
	return done
}

func TestOpenPageSharing(t *testing.T) {
	for _, test := range []struct {
		name           string
		sharingEnabled bool
		wantCalls      int32
	}{{"enabled", true, 1}, {"disabled", false, 3}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				firstPage, lastPage := make(chan struct{}), make(chan struct{})
				var firstCalls, lastCalls atomic.Int32
				client := pageClient(t, func(req *http.Request) (*http.Response, error) {
					assert.Equal(t, http.MethodGet, req.Method)
					if req.URL.Path == "/repos/owner/repo/commits/a/pulls" {
						return pageResponse(req, `[]`), nil
					}
					assert.Equal(t, "/repos/owner/repo/pulls", req.URL.Path)
					assert.Equal(t, "open", req.URL.Query().Get("state"))
					assert.Equal(t, "100", req.URL.Query().Get("per_page"))
					if req.URL.Query().Get("page") == "" {
						firstCalls.Add(1)
						<-firstPage
						resp := pageResponse(req, `[{"number":99,"head":{"sha":"other"}}]`)
						resp.Header.Set("Link", `<https://api.github.com/repos/owner/repo/pulls?page=3>; rel="next"`)
						return resp, nil
					}
					assert.Equal(t, "3", req.URL.Query().Get("page"))
					lastCalls.Add(1)
					<-lastPage
					return pageResponse(req, `[{"number":1,"head":{"sha":"a"},"labels":[{"name":"original"}]},{"number":2,"head":{"sha":"b"}},{"number":3,"head":{"sha":"a"}}]`), nil
				})
				ctx := t.Context()
				registry := metrics.NewPrefixedRegistry("bulldozer.")
				pages := NewOpenPullRequestPages(test.sharingEnabled, registry)
				reader := pages.ForClient(client)
				metricsHandler := prometheus.NewHandler(registry, prometheus.Config{})
				assertScrape := func(reads, fetches int32) {
					t.Helper()
					response := httptest.NewRecorder()
					metricsHandler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/metrics", nil))
					require.Equal(t, http.StatusOK, response.Code)
					assert.Contains(t, response.Body.String(), fmt.Sprintf("bulldozer_open_pr_page_reads_total{sharing_enabled=\"%t\"} %d\n", test.sharingEnabled, reads))
					assert.Contains(t, response.Body.String(), fmt.Sprintf("bulldozer_open_pr_page_fetches_total{sharing_enabled=\"%t\"} %d\n", test.sharingEnabled, fetches))
				}
				assertScrape(0, 0)
				status := discover(func() ([]*github.PullRequest, error) { return reader.ForStatus(ctx, "owner", "repo", "a", nil) })
				checkA := discover(func() ([]*github.PullRequest, error) { return reader.ForSHA(ctx, "owner", "repo", "a") })
				checkB := discover(func() ([]*github.PullRequest, error) { return reader.ForSHA(ctx, "owner", "repo", "b") })
				synctest.Wait()
				require.Equal(t, test.wantCalls, firstCalls.Load())
				assertScrape(3, test.wantCalls)
				close(firstPage)
				synctest.Wait()
				require.Equal(t, test.wantCalls, lastCalls.Load())
				close(lastPage)
				statusResult, firstCheck, secondCheck := <-status, <-checkA, <-checkB
				for _, result := range []discoveryResult{statusResult, firstCheck, secondCheck} {
					require.NoError(t, result.err)
				}
				require.Len(t, statusResult.prs, 2)
				require.Equal(t, statusResult.prs, firstCheck.prs)
				assert.Equal(t, 1, firstCheck.prs[0].GetNumber())
				assert.Equal(t, 3, firstCheck.prs[1].GetNumber())
				require.Len(t, secondCheck.prs, 1)
				assert.Equal(t, 2, secondCheck.prs[0].GetNumber())
				statusResult.prs[0].Labels[0].Name = "changed"
				assert.Equal(t, "original", firstCheck.prs[0].Labels[0].GetName())
				_, err := reader.ForSHA(ctx, "owner", "repo", "a")
				require.NoError(t, err)
				assert.Equal(t, test.wantCalls+1, firstCalls.Load())
				assert.Equal(t, test.wantCalls+1, lastCalls.Load())
				assertScrape(8, 2*(test.wantCalls+1))
			})
		})
	}
}

func TestOpenPageSharingKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		transport := func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			<-release
			return pageResponse(req, `[]`), nil
		}
		first, second := pageClient(t, transport), pageClient(t, transport)
		opts := github.PullRequestListOptions{State: "open", PerPage: 100}
		otherPage, otherSize := opts, opts
		otherPage.Page, otherSize.PerPage = 2, 50
		pages := NewOpenPullRequestPages(true, metrics.NewRegistry())
		keys := []openPageKey{
			{first, "owner", "repo", opts}, {second, "owner", "repo", opts},
			{first, "other", "repo", opts}, {first, "owner", "other", opts},
			{first, "owner", "repo", otherPage}, {first, "owner", "repo", otherSize},
		}
		errs := make(chan error, len(keys))
		for _, key := range keys {
			go func() {
				_, err := pages.read(t.Context(), key)
				errs <- err
			}()
		}
		synctest.Wait()
		assert.Equal(t, int32(len(keys)), calls.Load())
		close(release)
		for range keys {
			require.NoError(t, <-errs)
		}
	})
}

func TestOpenPageSharingCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		client := pageClient(t, func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			select {
			case <-release:
				return pageResponse(req, `[]`), nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})
		pages := NewOpenPullRequestPages(true, metrics.NewRegistry())
		reader := pages.ForClient(client)
		read := func(ctx context.Context) <-chan discoveryResult {
			return discover(func() ([]*github.PullRequest, error) { return reader.ForSHA(ctx, "owner", "repo", "a") })
		}
		leaderCtx, cancelLeader := context.WithCancel(t.Context())
		leader := read(leaderCtx)
		synctest.Wait()
		waiterCtx, cancelWaiter := context.WithCancel(t.Context())
		waiter := read(waiterCtx)
		healthy := read(t.Context())
		synctest.Wait()
		cancelLeader()
		cancelWaiter()
		synctest.Wait()
		// Both canceled handlers should finish while the shared request
		// is still blocked on behalf of the healthy handler.
		assert.Len(t, leader, 1)
		assert.Len(t, waiter, 1)
		assert.Empty(t, healthy)
		close(release)
		require.NoError(t, (<-healthy).err)
		require.ErrorIs(t, (<-leader).err, context.Canceled)
		require.ErrorIs(t, (<-waiter).err, context.Canceled)
		require.ErrorIs(t, (<-read(waiterCtx)).err, context.Canceled)
		assert.Equal(t, int32(1), calls.Load())
		assert.Equal(t, int64(3), pages.reads.Count())
		assert.Equal(t, int64(1), pages.fetches.Count())
	})
}

func TestOpenPageSharingTimeoutAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pages := NewOpenPullRequestPages(true, metrics.NewRegistry())
		var calls atomic.Int32
		client := pageClient(t, func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		read := func() ([]*github.PullRequest, error) {
			return pages.ForClient(client).ForSHA(t.Context(), "owner", "repo", "a")
		}
		first, second := discover(read), discover(read)
		require.ErrorIs(t, (<-first).err, context.DeadlineExceeded)
		require.ErrorIs(t, (<-second).err, context.DeadlineExceeded)
		assert.Equal(t, int32(1), calls.Load())
		retry := discover(read)
		synctest.Wait()
		pages.Close()
		require.ErrorIs(t, (<-retry).err, context.Canceled)
		_, err := read()
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, int32(2), calls.Load())
		assert.Equal(t, int64(3), pages.reads.Count())
		assert.Equal(t, int64(2), pages.fetches.Count())
	})
}

func TestOpenPageSharingRetriesAfterServerError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		client := pageClient(t, func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-release
				resp := pageResponse(req, `{"message":"unavailable"}`)
				resp.StatusCode = http.StatusServiceUnavailable
				return resp, nil
			}
			return pageResponse(req, `[{"number":1,"head":{"sha":"a"}}]`), nil
		})
		pages := NewOpenPullRequestPages(true, metrics.NewRegistry())
		reader := pages.ForClient(client)
		read := func() ([]*github.PullRequest, error) { return reader.ForSHA(t.Context(), "owner", "repo", "a") }
		first, second := discover(read), discover(read)
		synctest.Wait()
		close(release)
		require.Error(t, (<-first).err)
		require.Error(t, (<-second).err)
		assert.Equal(t, int64(2), pages.reads.Count())
		assert.Equal(t, int64(1), pages.fetches.Count())
		prs, err := read()
		require.NoError(t, err)
		require.Len(t, prs, 1)
		assert.Equal(t, int32(2), calls.Load())
	})
}

func TestOpenPageSharingPanicReachesBothCallersAndCanRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		failure := errors.New("shared read panicked")
		client := pageClient(t, func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-release
				panic(failure)
			}
			return pageResponse(req, `[{"number":1,"head":{"sha":"a"}}]`), nil
		})
		reader := NewOpenPullRequestPages(true, metrics.NewRegistry()).ForClient(client)
		read := func() ([]*github.PullRequest, error) { return reader.ForSHA(t.Context(), "owner", "repo", "a") }
		recovered := make(chan any, 2)
		for range 2 {
			go func() {
				defer func() { recovered <- recover() }()
				_, _ = read()
			}()
		}
		synctest.Wait()
		close(release)
		for range 2 {
			panicErr, ok := (<-recovered).(error)
			require.True(t, ok, "expected a panic on the caller's goroutine")
			require.ErrorIs(t, panicErr, failure)
		}
		prs, err := read()
		require.NoError(t, err)
		require.Len(t, prs, 1)
		assert.Equal(t, int32(2), calls.Load())
	})
}

type MockGitHubClient struct {
	mock.Mock
}

func (m *MockGitHubClient) ListPullRequestsWithCommit(ctx context.Context, owner, repo, sha string, opts *github.ListOptions) ([]*github.PullRequest, *github.Response, error) {
	args := m.Called(ctx, owner, repo, sha, opts)
	return args.Get(0).([]*github.PullRequest), args.Get(1).(*github.Response), args.Error(2)
}

func (m *MockGitHubClient) List(ctx context.Context, owner, repo string, opts *github.PullRequestListOptions) ([]*github.PullRequest, *github.Response, error) {
	args := m.Called(ctx, owner, repo, opts)
	return args.Get(0).([]*github.PullRequest), args.Get(1).(*github.Response), args.Error(2)
}

type MockGitHubBranchClient struct {
	mock.Mock
}

func (m *MockGitHubBranchClient) ListBranchesHeadCommit(ctx context.Context, owner, repo, sha string) ([]*github.BranchCommit, *github.Response, error) {
	args := m.Called(ctx, owner, repo, sha)
	return args.Get(0).([]*github.BranchCommit), args.Get(1).(*github.Response), args.Error(2)
}

func newPullRequest(state, headSHA string) *github.PullRequest {
	return &github.PullRequest{
		State: new(state),
		Head:  &github.PullRequestBranch{SHA: new(headSHA)},
	}
}

func TestGetOpenPullRequestsForSHA(t *testing.T) {
	mockClient := new(MockGitHubClient)
	ctx := context.Background()
	owner := "owner"
	repo := "repo"
	sha := "sha"

	pr := &github.PullRequest{
		State: new("open"),
		Head:  &github.PullRequestBranch{SHA: new(sha)},
	}

	mockClient.On("ListPullRequestsWithCommit", ctx, owner, repo, sha, mock.Anything).Return([]*github.PullRequest{pr}, &github.Response{NextPage: 0}, nil)

	prs, associated, err := getOpenPullRequestsForSHA(ctx, mockClient, owner, repo, sha)
	assert.NoError(t, err)
	assert.True(t, associated)
	assert.Len(t, prs, 1)
	assert.Equal(t, sha, prs[0].GetHead().GetSHA())

	mockClient.AssertExpectations(t)
}

func TestGetOpenPullRequestsForSHA_OnlyClosedPullRequests(t *testing.T) {
	mockClient := new(MockGitHubClient)
	ctx := context.Background()

	mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{newPullRequest("closed", "sha")}, &github.Response{NextPage: 0}, nil)

	prs, associated, err := getOpenPullRequestsForSHA(ctx, mockClient, "owner", "repo", "sha")
	assert.NoError(t, err)
	assert.True(t, associated)
	assert.Empty(t, prs)

	mockClient.AssertExpectations(t)
}

func TestListOpenPullRequestsForSHA(t *testing.T) {
	mockClient := new(MockGitHubClient)
	ctx := context.Background()
	owner := "owner"
	repo := "repo"
	sha := "sha"

	pr := &github.PullRequest{
		State: new("open"),
		Head:  &github.PullRequestBranch{SHA: new(sha)},
	}

	mockClient.On("List", ctx, owner, repo, mock.Anything).Return([]*github.PullRequest{pr}, &github.Response{NextPage: 0}, nil)

	prs, err := ListAllOpenPullRequestsFilteredBySHA(ctx, mockClient, owner, repo, sha)
	assert.NoError(t, err)
	assert.Len(t, prs, 1)
	assert.Equal(t, sha, prs[0].GetHead().GetSHA())

	mockClient.AssertExpectations(t)
}

func TestGetOpenPullRequestsForStatus_CommitAssociation(t *testing.T) {
	mockClient := new(MockGitHubClient)
	branchClient := new(MockGitHubBranchClient)
	ctx := context.Background()
	branches := []*github.Branch{{Name: new("feature")}}

	mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{newPullRequest("open", "sha")}, &github.Response{NextPage: 0}, nil).Once()

	prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, "owner", "repo", "sha", branches)
	assert.NoError(t, err)
	assert.Len(t, prs, 1)

	mockClient.AssertExpectations(t)
	mockClient.AssertNotCalled(t, "List", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	branchClient.AssertNotCalled(t, "ListBranchesHeadCommit", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestGetOpenPullRequestsForStatus_HeadBranch(t *testing.T) {
	mockClient := new(MockGitHubClient)
	branchClient := new(MockGitHubBranchClient)
	ctx := context.Background()
	branches := []*github.Branch{{Name: new("develop")}, {Name: new("feature")}}

	mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{newPullRequest("closed", "other")}, &github.Response{NextPage: 0}, nil).Once()
	branchClient.On("ListBranchesHeadCommit", ctx, "owner", "repo", "sha").Return([]*github.BranchCommit{{Name: new("develop")}}, &github.Response{}, nil).Once()
	mockClient.On("List", ctx, "owner", "repo", mock.MatchedBy(func(opts *github.PullRequestListOptions) bool {
		return opts.State == "open" && opts.Head == "owner:develop"
	})).Return([]*github.PullRequest{newPullRequest("open", "sha")}, &github.Response{NextPage: 0}, nil).Once()

	prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, "owner", "repo", "sha", branches)
	assert.NoError(t, err)
	assert.Len(t, prs, 1)

	mockClient.AssertExpectations(t)
	branchClient.AssertExpectations(t)
}

func TestGetOpenPullRequestsForStatus_NoHeadBranch(t *testing.T) {
	mockClient := new(MockGitHubClient)
	branchClient := new(MockGitHubBranchClient)
	ctx := context.Background()
	branches := []*github.Branch{{Name: new("feature")}}

	mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{newPullRequest("open", "newer")}, &github.Response{NextPage: 0}, nil).Once()
	branchClient.On("ListBranchesHeadCommit", ctx, "owner", "repo", "sha").Return([]*github.BranchCommit{}, &github.Response{}, nil).Once()

	prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, "owner", "repo", "sha", branches)
	assert.NoError(t, err)
	assert.Empty(t, prs)

	mockClient.AssertExpectations(t)
	branchClient.AssertExpectations(t)
	mockClient.AssertNotCalled(t, "List", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestGetOpenPullRequestsForStatus_Fork(t *testing.T) {
	mockClient := new(MockGitHubClient)
	branchClient := new(MockGitHubBranchClient)
	ctx := context.Background()

	mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{}, &github.Response{NextPage: 0}, nil).Once()
	mockClient.On("List", ctx, "owner", "repo", mock.MatchedBy(func(opts *github.PullRequestListOptions) bool {
		return opts.State == "open" && opts.Head == ""
	})).Return([]*github.PullRequest{newPullRequest("open", "other"), newPullRequest("open", "sha")}, &github.Response{NextPage: 0}, nil).Once()

	prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, "owner", "repo", "sha", nil)
	assert.NoError(t, err)
	assert.Len(t, prs, 1)
	assert.Equal(t, "sha", prs[0].GetHead().GetSHA())

	mockClient.AssertExpectations(t)
	branchClient.AssertNotCalled(t, "ListBranchesHeadCommit", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestGetOpenPullRequestsForStatus_DeletedBranch(t *testing.T) {
	mockClient := new(MockGitHubClient)
	branchClient := new(MockGitHubBranchClient)
	ctx := context.Background()

	mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{newPullRequest("closed", "sha")}, &github.Response{NextPage: 0}, nil).Once()

	prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, "owner", "repo", "sha", nil)
	assert.NoError(t, err)
	assert.Empty(t, prs)

	mockClient.AssertExpectations(t)
	mockClient.AssertNotCalled(t, "List", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	branchClient.AssertNotCalled(t, "ListBranchesHeadCommit", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestGetOpenPullRequestsForStatus_Errors(t *testing.T) {
	ctx := context.Background()
	branches := []*github.Branch{{Name: new("feature")}}

	t.Run("commit association", func(t *testing.T) {
		mockClient := new(MockGitHubClient)
		mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{}, &github.Response{}, assert.AnError).Once()

		prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, new(MockGitHubBranchClient), "owner", "repo", "sha", branches)
		assert.Error(t, err)
		assert.Nil(t, prs)
		mockClient.AssertExpectations(t)
	})

	t.Run("head branches", func(t *testing.T) {
		mockClient := new(MockGitHubClient)
		branchClient := new(MockGitHubBranchClient)
		mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{}, &github.Response{NextPage: 0}, nil).Once()
		branchClient.On("ListBranchesHeadCommit", ctx, "owner", "repo", "sha").Return([]*github.BranchCommit{}, &github.Response{}, assert.AnError).Once()

		prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, "owner", "repo", "sha", branches)
		assert.Error(t, err)
		assert.Nil(t, prs)
		mockClient.AssertExpectations(t)
		branchClient.AssertExpectations(t)
	})
}

func TestGetOpenPullRequestsForHeadBranches_SkipBranch(t *testing.T) {
	mockClient := new(MockGitHubClient)
	branchClient := new(MockGitHubBranchClient)
	ctx := context.Background()

	branchClient.On("ListBranchesHeadCommit", ctx, "owner", "repo", "sha").Return([]*github.BranchCommit{{Name: new("develop")}, {Name: new("feature")}}, &github.Response{}, nil).Once()
	mockClient.On("List", ctx, "owner", "repo", mock.MatchedBy(func(opts *github.PullRequestListOptions) bool {
		return opts.State == "open" && opts.Head == "owner:feature"
	})).Return([]*github.PullRequest{newPullRequest("open", "sha")}, &github.Response{NextPage: 0}, nil).Once()

	prs, err := GetOpenPullRequestsForHeadBranches(ctx, mockClient, branchClient, "owner", "repo", "sha", "develop")
	assert.NoError(t, err)
	assert.Len(t, prs, 1)

	mockClient.AssertExpectations(t)
	branchClient.AssertExpectations(t)
}

func TestListOpenPullRequestsForRef(t *testing.T) {
	mockClient := new(MockGitHubClient)
	ctx := context.Background()
	owner := "owner"
	repo := "repo"
	ref := "refs/heads/main"

	pr := &github.PullRequest{
		State: new("open"),
		Base:  &github.PullRequestBranch{Ref: new("main")},
	}

	mockClient.On("List", ctx, owner, repo, mock.Anything).Return([]*github.PullRequest{pr}, &github.Response{NextPage: 0}, nil)

	prs, err := GetAllOpenPullRequestsForRef(ctx, mockClient, owner, repo, ref)
	assert.NoError(t, err)
	assert.Len(t, prs, 1)
	assert.Equal(t, "main", prs[0].GetBase().GetRef())

	mockClient.AssertExpectations(t)
}
