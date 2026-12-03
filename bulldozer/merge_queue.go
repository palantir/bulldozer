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

	state, err := getMergeQueueState(ctx, m.client, pullCtx)
	if err != nil {
		return false, err
	}

	switch {
	case !state.Enabled:
		return false, errors.New("target branch requires a merge queue, but the pull request does not have one")
	case state.Queued:
		logger.Debug().Msg("Pull request is already in the merge queue")
		return true, nil
	case state.RemovedSinceHeadCommit:
		// The queue removes pull requests whose checks fail on the merged
		// result, and people remove pull requests they want to hold. Adding
		// them back would undo that, so wait for a newer commit instead.
		logger.Info().Msg("Pull request was removed from the merge queue after its head commit, not adding it again")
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
		PullRequestID:   state.ID,
		ExpectedHeadOid: &headSHA,
	}
	if err := m.client.Mutate(ctx, &mutation, input, nil); err != nil {
		return false, errors.Wrap(err, "failed to enqueue pull request")
	}

	logger.Info().Msg("Added pull request to the merge queue")
	return true, nil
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

type mergeQueueState struct {
	ID      githubv4.ID
	Enabled bool
	Queued  bool

	// RemovedSinceHeadCommit is true if the pull request was last removed
	// from the queue after the head commit was committed. GitHub does not
	// report which head commit was removed, so this compares times.
	RemovedSinceHeadCommit bool
}

// getMergeQueueState returns whether the base branch of a pull request has a
// merge queue and whether the pull request is or was in it. Only the GraphQL
// API reports merge queues.
func getMergeQueueState(ctx context.Context, client *githubv4.Client, pullCtx pull.Context) (*mergeQueueState, error) {
	if client == nil {
		return nil, errors.New("no GitHub GraphQL client")
	}

	var q struct {
		Repository struct {
			PullRequest struct {
				ID                  githubv4.ID
				IsMergeQueueEnabled bool
				IsInMergeQueue      bool
				TimelineItems       struct {
					Nodes []struct {
						RemovedFromMergeQueueEvent struct {
							CreatedAt githubv4.DateTime
						} `graphql:"... on RemovedFromMergeQueueEvent"`
					}
				} `graphql:"timelineItems(last: 1, itemTypes: [REMOVED_FROM_MERGE_QUEUE_EVENT])"`
			} `graphql:"pullRequest(number: $number)"`
			Head struct {
				Commit struct {
					CommittedDate githubv4.DateTime
				} `graphql:"... on Commit"`
			} `graphql:"head: object(oid: $head)"`
		} `graphql:"repository(owner: $owner, name: $name)"`
	}
	vars := map[string]any{
		"owner":  githubv4.String(pullCtx.Owner()),
		"name":   githubv4.String(pullCtx.Repo()),
		"number": githubv4.Int(pullCtx.Number()),
		"head":   githubv4.GitObjectID(pullCtx.HeadSHA()),
	}
	if err := client.Query(ctx, &q, vars); err != nil {
		return nil, errors.Wrap(err, "failed to get merge queue state")
	}

	pr := q.Repository.PullRequest
	state := &mergeQueueState{
		ID:      pr.ID,
		Enabled: pr.IsMergeQueueEnabled,
		Queued:  pr.IsInMergeQueue,
	}
	if nodes := pr.TimelineItems.Nodes; len(nodes) > 0 {
		removedAt := nodes[0].RemovedFromMergeQueueEvent.CreatedAt.Time
		committedAt := q.Repository.Head.Commit.CommittedDate.Time
		state.RemovedSinceHeadCommit = removedAt.After(committedAt)
	}
	return state, nil
}
