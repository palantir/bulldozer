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

package pull

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/pkg/errors"
	"github.com/rcrowley/go-metrics"
	"github.com/rs/zerolog"
	"golang.org/x/sync/singleflight"
)

// GitHubPullRequestClient is an interface that wraps the methods used from the github.Client.
type GitHubPullRequestClient interface {
	ListPullRequestsWithCommit(ctx context.Context, owner, repo, sha string, opts *github.ListOptions) ([]*github.PullRequest, *github.Response, error)
	List(ctx context.Context, owner, repo string, opts *github.PullRequestListOptions) ([]*github.PullRequest, *github.Response, error)
}

// GitHubBranchClient is an interface that wraps the methods used from the github.RepositoriesService.
type GitHubBranchClient interface {
	ListBranchesHeadCommit(ctx context.Context, owner, repo, sha string) ([]*github.BranchCommit, *github.Response, error)
}

// getOpenPullRequestsForSHA returns all open pull requests where the HEAD of the source branch
// matches the given SHA. It also reports whether any pull request is associated with the SHA.
func getOpenPullRequestsForSHA(ctx context.Context, client GitHubPullRequestClient, owner, repo, sha string) ([]*github.PullRequest, bool, error) {
	logger := zerolog.Ctx(ctx)
	var results []*github.PullRequest
	associated := false
	opts := &github.ListOptions{PerPage: 100}

	for {
		prs, resp, err := client.ListPullRequestsWithCommit(ctx, owner, repo, sha, opts)
		if err != nil {
			return nil, false, errors.Wrapf(err, "failed to list pull requests for repository %s/%s", owner, repo)
		}
		associated = associated || len(prs) > 0

		for _, pr := range prs {
			if pr.GetState() == "open" && pr.GetHead().GetSHA() == sha {
				logger.Debug().Msgf("found open pull request with sha %s", pr.GetHead().GetSHA())
				results = append(results, pr)
			}
		}

		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	return results, associated, nil
}

// ListAllOpenPullRequestsFilteredBySHA returns all open pull requests where the HEAD of the source branch
// matches the given SHA by fetching all open PRs and filtering.
func ListAllOpenPullRequestsFilteredBySHA(ctx context.Context, client GitHubPullRequestClient, owner, repo, sha string) ([]*github.PullRequest, error) {
	return (Discovery{pulls: client}).ForSHA(ctx, owner, repo, sha)
}

type Discovery struct {
	pulls    GitHubPullRequestClient
	branches GitHubBranchClient
	readPage func(context.Context, string, string, github.PullRequestListOptions) (openPRPage, error)
}

func (discovery Discovery) ForSHA(ctx context.Context, owner, repo, sha string) ([]*github.PullRequest, error) {
	logger := zerolog.Ctx(ctx)
	var results []*github.PullRequest
	opts := github.PullRequestListOptions{
		State:   "open",
		PerPage: 100,
	}

	for {
		var page openPRPage
		var err error
		if discovery.readPage == nil {
			page, err = listOpenPage(ctx, discovery.pulls, owner, repo, opts)
		} else {
			page, err = discovery.readPage(ctx, owner, repo, opts)
		}
		if err != nil {
			return nil, errors.Wrapf(err, "failed to list pull requests for repository %s/%s", owner, repo)
		}

		for _, pr := range page.pulls {
			if pr.Head.GetSHA() == sha {
				if page.shared {
					pr, err = clonePullRequest(pr)
					if err != nil {
						return nil, err
					}
				}
				logger.Debug().Msgf("found open pull request with sha %s", pr.Head.GetSHA())
				results = append(results, pr)
			}
		}

		if page.next == 0 {
			break
		}
		opts.Page = page.next
	}

	return results, nil
}

// GetOpenPullRequestsForStatus returns all open pull requests where the HEAD of the source branch
// matches the SHA of a status event. The branches are the branches in the status event, which contain
// the SHA. A list of all open pull requests is expensive in repositories with many open pull requests,
// so this function gets it only when the SHA is on no branch and has no pull requests. This is the
// case for the head of a pull request from a fork.
func GetOpenPullRequestsForStatus(ctx context.Context, prClient GitHubPullRequestClient, branchClient GitHubBranchClient, owner, repo, sha string, branches []*github.Branch) ([]*github.PullRequest, error) {
	return (Discovery{pulls: prClient, branches: branchClient}).ForStatus(ctx, owner, repo, sha, branches)
}

func (discovery Discovery) ForStatus(ctx context.Context, owner, repo, sha string, branches []*github.Branch) ([]*github.PullRequest, error) {
	logger := zerolog.Ctx(ctx)

	prs, associated, err := getOpenPullRequestsForSHA(ctx, discovery.pulls, owner, repo, sha)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get open pull requests matching the SHA")
	}
	if len(prs) > 0 {
		return prs, nil
	}

	if len(branches) > 0 {
		logger.Debug().Msg("no open pull requests found via commit association, searching pull requests from branches with the SHA as head")
		prs, err = GetOpenPullRequestsForHeadBranches(ctx, discovery.pulls, discovery.branches, owner, repo, sha, "")
		if err != nil {
			return nil, errors.Wrap(err, "failed to get open pull requests from branches matching the SHA")
		}
		return prs, nil
	}

	if associated {
		logger.Debug().Msg("SHA is on no branch and its pull requests are not open with the SHA as head")
		return nil, nil
	}

	logger.Debug().Msg("SHA is on no branch and has no pull requests, searching all pull requests by SHA")
	prs, err = discovery.ForSHA(ctx, owner, repo, sha)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list open pull requests matching the SHA")
	}
	return prs, nil
}

type openPRPage struct {
	pulls  []*github.PullRequest
	next   int
	shared bool
}

func listOpenPage(ctx context.Context, client GitHubPullRequestClient, owner, repo string, opts github.PullRequestListOptions) (openPRPage, error) {
	prs, resp, err := client.List(ctx, owner, repo, &opts)
	if err != nil {
		return openPRPage{}, err
	}
	return openPRPage{pulls: prs, next: resp.NextPage}, nil
}

func clonePullRequest(pr *github.PullRequest) (*github.PullRequest, error) {
	data, err := json.Marshal(pr)
	if err != nil {
		return nil, err
	}
	var result github.PullRequest
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

type openPageKey struct {
	client *github.Client
	owner  string
	repo   string
	opts   github.PullRequestListOptions
}

type OpenPullRequestPages struct {
	sharingEnabled bool
	reads          metrics.Counter
	fetches        metrics.Counter
	group          singleflight.Group
	shutdown       context.Context
	cancel         context.CancelFunc
}

func NewOpenPullRequestPages(sharingEnabled bool, registry metrics.Registry) *OpenPullRequestPages {
	shutdown, cancel := context.WithCancel(context.Background())
	label := fmt.Sprintf("[sharing_enabled:%t]", sharingEnabled)
	return &OpenPullRequestPages{
		sharingEnabled: sharingEnabled,
		reads:          metrics.GetOrRegisterCounter("open_pr_page.reads.total"+label, registry),
		fetches:        metrics.GetOrRegisterCounter("open_pr_page.fetches.total"+label, registry),
		shutdown:       shutdown,
		cancel:         cancel,
	}
}

func (pages *OpenPullRequestPages) ForClient(client *github.Client) Discovery {
	discovery := Discovery{pulls: client.PullRequests, branches: client.Repositories}
	if pages != nil {
		discovery.readPage = func(ctx context.Context, owner, repo string, opts github.PullRequestListOptions) (openPRPage, error) {
			return pages.read(ctx, openPageKey{client, owner, repo, opts})
		}
	}
	return discovery
}

func (pages *OpenPullRequestPages) read(ctx context.Context, key openPageKey) (openPRPage, error) {
	if err := ctx.Err(); err != nil {
		return openPRPage{}, err
	}
	if err := pages.shutdown.Err(); err != nil {
		return openPRPage{}, err
	}
	pages.reads.Inc(1)
	fetch := func(readCtx context.Context) (openPRPage, error) {
		pages.fetches.Inc(1)
		return listOpenPage(readCtx, key.client.PullRequests, key.owner, key.repo, key.opts)
	}
	if !pages.sharingEnabled {
		return fetch(ctx)
	}
	flightKey := fmt.Sprintf("%p:%q:%q:%#v", key.client, key.owner, key.repo, key.opts)
	type fetchPanic struct{ value any }
	result := pages.group.DoChan(flightKey, func() (value any, err error) {
		// DoChan runs the fetch on a separate goroutine. Propagate panics to
		// the waiting handlers so their recovery middleware still runs.
		defer func() {
			if v := recover(); v != nil {
				value = fetchPanic{v}
			}
		}()

		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		stop := context.AfterFunc(pages.shutdown, cancel)
		defer stop()
		return fetch(readCtx)
	})
	select {
	case <-ctx.Done():
		return openPRPage{}, ctx.Err()
	case res := <-result:
		if p, ok := res.Val.(fetchPanic); ok {
			panic(p.value)
		}
		if err := ctx.Err(); err != nil {
			return openPRPage{}, err
		}
		if res.Err != nil {
			return openPRPage{}, res.Err
		}
		page := res.Val.(openPRPage)
		page.shared = res.Shared
		return page, nil
	}
}

func (pages *OpenPullRequestPages) Close() {
	pages.cancel()
}

// GetOpenPullRequestsForHeadBranches returns the open pull requests from the branches that have the given SHA as head.
// It does not examine the branch with the name skipBranch.
func GetOpenPullRequestsForHeadBranches(ctx context.Context, prClient GitHubPullRequestClient, branchClient GitHubBranchClient, owner, repo, sha, skipBranch string) ([]*github.PullRequest, error) {
	branches, _, err := branchClient.ListBranchesHeadCommit(ctx, owner, repo, sha)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to list branches with head %s in repository %s/%s", sha, owner, repo)
	}

	var results []*github.PullRequest
	for _, branch := range branches {
		if branch.GetName() == skipBranch {
			continue
		}
		opts := &github.PullRequestListOptions{
			State:   "open",
			Head:    owner + ":" + branch.GetName(),
			PerPage: 100,
		}

		for {
			prs, resp, err := prClient.List(ctx, owner, repo, opts)
			if err != nil {
				return nil, errors.Wrapf(err, "failed to list pull requests for repository %s/%s", owner, repo)
			}

			for _, pr := range prs {
				if pr.GetHead().GetSHA() == sha {
					results = append(results, pr)
				}
			}

			if resp.NextPage == 0 {
				break
			}
			opts.Page = resp.NextPage
		}
	}

	return results, nil
}

// GetAllOpenPullRequestsForRef returns all open pull requests for a given base branch reference.
func GetAllOpenPullRequestsForRef(ctx context.Context, client GitHubPullRequestClient, owner, repo, ref string) ([]*github.PullRequest, error) {
	logger := zerolog.Ctx(ctx)
	ref = strings.TrimPrefix(ref, "refs/heads/")
	opts := &github.PullRequestListOptions{
		State:   "open",
		Base:    ref,
		PerPage: 100,
	}

	var results []*github.PullRequest
	for {
		prs, resp, err := client.List(ctx, owner, repo, opts)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to list pull requests for repository %s/%s", owner, repo)
		}

		for _, pr := range prs {
			logger.Debug().Msgf("found open pull request with base ref %s", pr.GetBase().GetRef())
			results = append(results, pr)
		}

		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	return results, nil
}
