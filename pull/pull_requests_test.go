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
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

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

func (m *MockGitHubClient) Get(ctx context.Context, owner, repo string, number int) (*github.PullRequest, *github.Response, error) {
	args := m.Called(ctx, owner, repo, number)
	pr, _ := args.Get(0).(*github.PullRequest)
	return pr, args.Get(1).(*github.Response), args.Error(2)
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

func newForkPullRequest(number int, state, headSHA string) *github.PullRequest {
	return &github.PullRequest{
		Number: new(number),
		State:  new(state),
		Head:   &github.PullRequestBranch{SHA: new(headSHA), Repo: &github.Repository{ID: new(int64(2))}},
		Base:   &github.PullRequestBranch{Repo: &github.Repository{ID: new(int64(1))}},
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

func TestGetOpenPullRequestsForStatus_CommitAssociation(t *testing.T) {
	mockClient := new(MockGitHubClient)
	branchClient := new(MockGitHubBranchClient)
	ctx := context.Background()
	branches := []*github.Branch{{Name: new("feature")}}

	mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{newPullRequest("open", "sha")}, &github.Response{NextPage: 0}, nil).Once()

	prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, nil, "owner", "repo", "sha", branches)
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

	prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, nil, "owner", "repo", "sha", branches)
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

	prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, nil, "owner", "repo", "sha", branches)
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
	forks := NewForkPullRequestCache(time.Minute)
	pr := newForkPullRequest(2, "open", "sha")

	mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{}, &github.Response{NextPage: 0}, nil).Twice()
	mockClient.On("List", ctx, "owner", "repo", mock.MatchedBy(func(opts *github.PullRequestListOptions) bool {
		return opts.State == "open" && opts.Head == ""
	})).Return([]*github.PullRequest{newForkPullRequest(1, "open", "other"), pr}, &github.Response{NextPage: 0}, nil).Once()
	mockClient.On("Get", ctx, "owner", "repo", 2).Return(pr, &github.Response{}, nil).Twice()

	for range 2 {
		prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, forks, "owner", "repo", "sha", nil)
		assert.NoError(t, err)
		assert.Equal(t, []*github.PullRequest{pr}, prs)
	}

	mockClient.AssertExpectations(t)
	branchClient.AssertNotCalled(t, "ListBranchesHeadCommit", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestGetOpenPullRequestsForStatus_DeletedBranch(t *testing.T) {
	mockClient := new(MockGitHubClient)
	branchClient := new(MockGitHubBranchClient)
	ctx := context.Background()

	mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{newPullRequest("closed", "sha")}, &github.Response{NextPage: 0}, nil).Once()

	prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, nil, "owner", "repo", "sha", nil)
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

		prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, new(MockGitHubBranchClient), nil, "owner", "repo", "sha", branches)
		assert.Error(t, err)
		assert.Nil(t, prs)
		mockClient.AssertExpectations(t)
	})

	t.Run("head branches", func(t *testing.T) {
		mockClient := new(MockGitHubClient)
		branchClient := new(MockGitHubBranchClient)
		mockClient.On("ListPullRequestsWithCommit", ctx, "owner", "repo", "sha", mock.Anything).Return([]*github.PullRequest{}, &github.Response{NextPage: 0}, nil).Once()
		branchClient.On("ListBranchesHeadCommit", ctx, "owner", "repo", "sha").Return([]*github.BranchCommit{}, &github.Response{}, assert.AnError).Once()

		prs, err := GetOpenPullRequestsForStatus(ctx, mockClient, branchClient, nil, "owner", "repo", "sha", branches)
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
