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
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
)

const maxForkPullRequestCacheRepositories = 10000

// ForkPullRequestCache keeps the numbers of the open pull requests from forks in a repository for a fixed
// time, with the head SHA as key. It lists the open pull requests of a repository only one time for each
// period, also when it gets many requests at the same time. It is safe for concurrent use. A nil
// *ForkPullRequestCache stores nothing.
type ForkPullRequestCache struct {
	ttl             time.Duration
	maxRepositories int

	mu    sync.Mutex
	repos map[string]*forkRepository
}

type forkRepository struct {
	// token holds a value while a goroutine lists the open pull requests of the repository.
	token chan struct{}

	// The mutex of the cache protects these fields.
	expires time.Time
	numbers map[string][]int
}

// NewForkPullRequestCache returns a cache that keeps the pull requests of a repository for ttl. It returns
// nil, which stores nothing, when ttl is not positive.
func NewForkPullRequestCache(ttl time.Duration) *ForkPullRequestCache {
	if ttl <= 0 {
		return nil
	}
	return &ForkPullRequestCache{
		ttl:             ttl,
		maxRepositories: maxForkPullRequestCacheRepositories,
		repos:           make(map[string]*forkRepository),
	}
}

// GetOpenPullRequests returns the open pull requests from forks that have the SHA as head. The cache keeps
// only the pull request numbers, thus this function gets each pull request again before it returns it.
func (c *ForkPullRequestCache) GetOpenPullRequests(ctx context.Context, client GitHubPullRequestClient, owner, repo, sha string) ([]*github.PullRequest, error) {
	numbers, cached, err := c.numbers(ctx, client, owner, repo, sha)
	if err != nil {
		return nil, err
	}

	var results []*github.PullRequest
	for _, number := range numbers {
		pr, _, err := client.Get(ctx, owner, repo, number)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get pull request %s/%s#%d", owner, repo, number)
		}
		if pr.GetState() == "open" && pr.GetHead().GetSHA() == sha {
			results = append(results, pr)
		}
	}

	zerolog.Ctx(ctx).Info().
		Str("sha", sha).
		Bool("cached", cached).
		Int("fork_pull_requests", len(results)).
		Msg("Searched the open pull requests from forks for the SHA")
	return results, nil
}

// Invalidate removes the pull requests of a repository from the cache.
func (c *ForkPullRequestCache) Invalidate(owner, repo string) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.repos, forkRepositoryKey(owner, repo))
}

func (c *ForkPullRequestCache) numbers(ctx context.Context, client GitHubPullRequestClient, owner, repo, sha string) ([]int, bool, error) {
	if c == nil {
		numbers, err := listOpenForkPullRequests(ctx, client, owner, repo)
		if err != nil {
			return nil, false, err
		}
		return numbers[sha], false, nil
	}

	r := c.repository(owner, repo)
	if numbers, ok := c.lookup(r, sha); ok {
		return numbers, true, nil
	}

	select {
	case r.token <- struct{}{}:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	defer func() { <-r.token }()

	if numbers, ok := c.lookup(r, sha); ok {
		return numbers, true, nil
	}

	numbers, err := listOpenForkPullRequests(ctx, client, owner, repo)
	if err != nil {
		return nil, false, err
	}

	c.mu.Lock()
	r.numbers = numbers
	r.expires = time.Now().Add(c.ttl)
	c.mu.Unlock()

	return numbers[sha], false, nil
}

func (c *ForkPullRequestCache) repository(owner, repo string) *forkRepository {
	key := forkRepositoryKey(owner, repo)

	c.mu.Lock()
	defer c.mu.Unlock()

	r, ok := c.repos[key]
	if !ok {
		if len(c.repos) >= c.maxRepositories {
			c.removeExpired()
		}
		r = &forkRepository{token: make(chan struct{}, 1)}
		c.repos[key] = r
	}
	return r
}

func (c *ForkPullRequestCache) removeExpired() {
	now := time.Now()
	for key, r := range c.repos {
		if len(r.token) == 0 && !now.Before(r.expires) {
			delete(c.repos, key)
		}
	}
}

func (c *ForkPullRequestCache) lookup(r *forkRepository, sha string) ([]int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !time.Now().Before(r.expires) {
		return nil, false
	}
	return r.numbers[sha], true
}

func forkRepositoryKey(owner, repo string) string {
	return strings.ToLower(owner + "/" + repo)
}

// listOpenForkPullRequests lists all open pull requests in a repository. It returns the numbers of the pull
// requests from forks, with the head SHA as key.
func listOpenForkPullRequests(ctx context.Context, client GitHubPullRequestClient, owner, repo string) (map[string][]int, error) {
	numbers := make(map[string][]int)
	seen := make(map[int]bool)
	opts := &github.PullRequestListOptions{
		State:   "open",
		PerPage: 100,
	}

	for {
		prs, resp, err := client.List(ctx, owner, repo, opts)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to list pull requests for repository %s/%s", owner, repo)
		}

		for _, pr := range prs {
			if IsFromFork(pr) && !seen[pr.GetNumber()] {
				seen[pr.GetNumber()] = true
				sha := pr.GetHead().GetSHA()
				numbers[sha] = append(numbers[sha], pr.GetNumber())
			}
		}

		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	return numbers, nil
}

// IsFromFork returns true if the head repository of the pull request is not the base repository. This is
// also true when the head repository does not exist.
func IsFromFork(pr *github.PullRequest) bool {
	return pr.GetHead().GetRepo().GetID() != pr.GetBase().GetRepo().GetID()
}
