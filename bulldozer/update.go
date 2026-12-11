// Copyright 2018 Palantir Technologies, Inc.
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

package bulldozer

import (
	"context"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/bulldozer/pull"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
	"github.com/shurcooL/githubv4"
)

func UpdatePR(ctx context.Context, pullCtx pull.Context, client *github.Client, v4client *githubv4.Client, pr *github.PullRequest, updateConfig UpdateConfig, baseRef string) bool {
	logger := zerolog.Ctx(ctx)

	if pr.GetState() == "closed" {
		logger.Debug().Msg("Pull request already closed")
		return false
	}

	if pr.Head.Repo.GetFork() {
		logger.Debug().Msg("Pull request is from a fork, cannot keep it up to date with base ref")
		return false
	}

	comparison, _, err := client.Repositories.CompareCommits(ctx, pullCtx.Owner(), pullCtx.Repo(), baseRef, pr.GetHead().GetSHA(), nil)
	if err != nil {
		logger.Error().Err(errors.WithStack(err)).Msgf("Cannot compare %s and %s for %q", baseRef, pr.GetHead().GetSHA(), pullCtx.Locator())
		return false
	}
	if comparison.GetBehindBy() == 0 {
		logger.Debug().Msg("Pull request is not out of date, not updating")
		return false
	}

	// A merge queue tests the pull request against the latest base branch, so
	// an update is not needed while the pull request is queued, and it would
	// push a new head commit while the queue tests the old one
	if state, err := getMergeQueueState(ctx, v4client, pullCtx); err != nil {
		logger.Debug().Err(err).Msg("Failed to determine if pull request is in a merge queue, updating anyway")
	} else if state.Queued {
		logger.Debug().Msg("Pull request is in the merge queue, not updating")
		return false
	}

	logger.Debug().Msg("Pull request is not up to date, attempting an update")
	mergeCommit, _, err := client.Repositories.Merge(ctx, pullCtx.Owner(), pullCtx.Repo(), github.RepositoryMergeRequest{
		Base: pr.Head.GetRef(),
		Head: baseRef,
	})
	if err != nil {
		logger.Error().Err(errors.WithStack(err)).Msg("Update merge failed unexpectedly")
		return false
	}
	logger.Info().Msgf("Successfully updated pull request from base ref %s as merge %s", baseRef, mergeCommit.GetSHA())
	return true
}
