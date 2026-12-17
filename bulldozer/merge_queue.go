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

package bulldozer

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/bulldozer/pull"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
	"github.com/shurcooL/githubv4"
)

// ErrQueued is returned by MergeQueueMerger when a pull request was added to
// the merge queue of its base branch, or was already in it, instead of merged.
var ErrQueued = errors.New("pull request is in the merge queue")

// MergeQueueMerger adds pull requests to the merge queue of their base branch
// when GitHub rejects a merge because the branch requires a merge queue. All
// other merges, and all failures, are left to the wrapped Merger.
type MergeQueueMerger struct {
	Merger
	client *githubv4.Client
}

// NewMergeQueueMerger returns a Merger that uses client, which must act as the
// same identity as merger, to add pull requests to merge queues.
func NewMergeQueueMerger(merger Merger, client *githubv4.Client) Merger {
	return &MergeQueueMerger{
		Merger: merger,
		client: client,
	}
}

func (m *MergeQueueMerger) Merge(ctx context.Context, pullCtx pull.Context, method MergeMethod, msg CommitMessage) (string, error) {
	sha, err := m.Merger.Merge(ctx, pullCtx, method, msg)

	// A merge queue sets its own merge method, so it cannot honor ff-only
	if err == nil || method == FastForwardOnly || !isMergeQueueRequiredError(err) {
		return sha, err
	}

	queued, qerr := m.enqueue(ctx, pullCtx)
	if qerr != nil {
		zerolog.Ctx(ctx).Info().Err(qerr).Msg("Failed to add pull request to the merge queue")
	}
	if !queued {
		return "", err
	}
	return "", ErrQueued
}

// enqueue adds the pull request to the merge queue of its base branch and
// returns true if the pull request is in the queue afterwards.
func (m *MergeQueueMerger) enqueue(ctx context.Context, pullCtx pull.Context) (bool, error) {
	logger := zerolog.Ctx(ctx)

	state, err := pullCtx.MergeQueue(ctx)
	if err != nil {
		return false, err
	}

	switch {
	case !state.Enabled:
		return false, errors.New("target branch requires a merge queue, but the pull request does not have one")
	case state.Queued:
		logger.Debug().Msg("Pull request is already in the merge queue")
		return true, nil
	case headWasQueued(state):
		// The queue removes pull requests whose checks fail on the merged
		// result, and people remove pull requests they want to hold. Adding
		// them back would undo that, so wait for a newer commit instead.
		logger.Info().Msg("Pull request was removed from the merge queue at its current head commit, not adding it again")
		return false, nil
	}

	// Bind the queue entry to the commit that was evaluated, as defaultMerge
	// does for direct merges
	var mutation struct {
		EnqueuePullRequest struct {
			ClientMutationID string
		} `graphql:"enqueuePullRequest(input: $input)"`
	}
	headSHA := githubv4.GitObjectID(pullCtx.HeadSHA())
	input := githubv4.EnqueuePullRequestInput{
		PullRequestID:   state.PullRequestID,
		ExpectedHeadOid: &headSHA,
	}
	if err := m.client.Mutate(ctx, &mutation, input, nil); err != nil {
		return false, errors.Wrap(err, "failed to enqueue pull request")
	}

	logger.Info().Msg("Added pull request to the merge queue")
	return true, nil
}

// DequeueOutdatedPR removes a pull request that bulldozer merges from the
// merge queue if its head commit is newer than its queue entry. The queue
// keeps the head commit a pull request was added with and merges only that,
// so commits pushed later would not be merged. Bulldozer adds the pull
// request again once the new head commit meets the merge conditions.
func DequeueOutdatedPR(ctx context.Context, pullCtx pull.Context, client *githubv4.Client, mergeConfig MergeConfig) error {
	logger := zerolog.Ctx(ctx)

	if mergeConfig.Ignore.Enabled() {
		if ignored, _, err := IsPRIgnored(ctx, pullCtx, mergeConfig.Ignore); err != nil || ignored {
			return err
		}
	}
	if mergeConfig.Trigger.Enabled() {
		if triggered, _, err := IsPRTriggered(ctx, pullCtx, mergeConfig.Trigger); err != nil || !triggered {
			return err
		}
	}

	state, err := pullCtx.MergeQueue(ctx)
	if err != nil {
		logger.Debug().Err(err).Msg("Failed to determine if pull request is in a merge queue")
		return nil
	}
	if !state.Queued || headWasQueued(state) {
		return nil
	}

	var mutation struct {
		DequeuePullRequest struct {
			ClientMutationID string
		} `graphql:"dequeuePullRequest(input: $input)"`
	}
	input := githubv4.DequeuePullRequestInput{ID: state.PullRequestID}
	if err := client.Mutate(ctx, &mutation, input, nil); err != nil {
		return errors.Wrap(err, "failed to dequeue pull request")
	}

	logger.Info().Msg("Removed pull request from the merge queue because it has a newer head commit")
	return nil
}

// headWasQueued returns true if the head commit of the pull request is not
// newer than the last time the pull request was added to the merge queue, so
// that the queue has or had this commit. GitHub does not report which head
// commit a queue entry has, so this compares times.
func headWasQueued(state *pull.MergeQueueState) bool {
	return !state.LastAddedAt.IsZero() && !state.HeadCommittedAt.After(state.LastAddedAt)
}

// isMergeQueueRequiredError returns true if err is GitHub rejecting a direct
// merge because the target branch only accepts changes through a merge queue.
func isMergeQueueRequiredError(err error) bool {
	gerr, ok := errors.Cause(err).(*github.ErrorResponse)
	if !ok || gerr.Response == nil || gerr.Response.StatusCode != http.StatusMethodNotAllowed {
		return false
	}
	return strings.Contains(strings.ToLower(gerr.Message), "merge queue")
}
