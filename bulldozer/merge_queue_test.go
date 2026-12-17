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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/bulldozer/pull"
	"github.com/palantir/bulldozer/pull/pulltest"
	"github.com/pkg/errors"
	"github.com/shurcooL/githubv4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testPullRequestID = "PR_kwDOtest"
	testHeadSHA       = "8dd53b0e5c0d0a1b6b3c9e2f4a7d8c1e0f9b2a3c"
)

var (
	testCommittedAt = time.Date(2026, 11, 5, 12, 41, 9, 0, time.UTC)
	beforeCommit    = testCommittedAt.Add(-time.Hour)
	afterCommit     = testCommittedAt.Add(time.Hour)
)

// mutationRecorder records the merge queue mutations it receives. The merge
// queue state is read from pull.Context, so no queries reach it.
type mutationRecorder struct {
	Fail bool

	Mutations []string
	Inputs    []map[string]any
}

func (r *mutationRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Query     string
		Variables struct {
			Input map[string]any
		}
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	name := "enqueuePullRequest"
	if strings.Contains(body.Query, "dequeuePullRequest") {
		name = "dequeuePullRequest"
	}
	r.Mutations = append(r.Mutations, name)
	r.Inputs = append(r.Inputs, body.Variables.Input)

	w.Header().Set("Content-Type", "application/json")
	if r.Fail {
		_, _ = w.Write([]byte(`{"data": null, "errors": [{"type": "FORBIDDEN", "message": "Resource not accessible by integration"}]}`))
		return
	}
	_, _ = fmt.Fprintf(w, `{"data": {%q: {"clientMutationId": null}}}`, name)
}

func (r *mutationRecorder) client(t *testing.T) *githubv4.Client {
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return githubv4.NewEnterpriseClient(srv.URL, srv.Client())
}

func methodNotAllowed(message string) error {
	return github.CheckResponse(&http.Response{
		StatusCode: http.StatusMethodNotAllowed,
		Body:       io.NopCloser(bytes.NewReader(fmt.Appendf(nil, `{"message": %q}`, message))),
	})
}

var errMergeQueueRequired = methodNotAllowed("Repository rule violations found\n\nChanges must be made through the merge queue\n\n")

func TestMergeQueueMerger(t *testing.T) {
	errReviewRequired := methodNotAllowed("At least 1 approving review is required by reviewers with write access.")

	tests := map[string]struct {
		Method     MergeMethod
		MergeError error
		State      pull.MergeQueueState
		StateError error
		Fail       bool

		ExpectedError   error
		ExpectedEnqueue bool
	}{
		"mergedDirectly": {
			Method: SquashAndMerge,
		},
		"otherRejection": {
			Method:        SquashAndMerge,
			MergeError:    errReviewRequired,
			ExpectedError: errReviewRequired,
		},
		"enqueued": {
			Method:          SquashAndMerge,
			MergeError:      errMergeQueueRequired,
			State:           pull.MergeQueueState{Enabled: true, HeadCommittedAt: testCommittedAt},
			ExpectedError:   ErrQueued,
			ExpectedEnqueue: true,
		},
		"alreadyQueued": {
			Method:        SquashAndMerge,
			MergeError:    errMergeQueueRequired,
			State:         pull.MergeQueueState{Enabled: true, Queued: true, LastAddedAt: afterCommit, HeadCommittedAt: testCommittedAt},
			ExpectedError: ErrQueued,
		},
		"removedAtHead": {
			Method:        SquashAndMerge,
			MergeError:    errMergeQueueRequired,
			State:         pull.MergeQueueState{Enabled: true, LastAddedAt: afterCommit, HeadCommittedAt: testCommittedAt},
			ExpectedError: errMergeQueueRequired,
		},
		"removedHeadUnknown": {
			Method:        SquashAndMerge,
			MergeError:    errMergeQueueRequired,
			State:         pull.MergeQueueState{Enabled: true, LastAddedAt: afterCommit},
			ExpectedError: errMergeQueueRequired,
		},
		"newCommitSinceRemoval": {
			Method:          SquashAndMerge,
			MergeError:      errMergeQueueRequired,
			State:           pull.MergeQueueState{Enabled: true, LastAddedAt: beforeCommit, HeadCommittedAt: testCommittedAt},
			ExpectedError:   ErrQueued,
			ExpectedEnqueue: true,
		},
		"queueNotEnabled": {
			Method:        SquashAndMerge,
			MergeError:    errMergeQueueRequired,
			ExpectedError: errMergeQueueRequired,
		},
		"stateFails": {
			Method:        SquashAndMerge,
			MergeError:    errMergeQueueRequired,
			StateError:    errors.New("failed to get merge queue state"),
			ExpectedError: errMergeQueueRequired,
		},
		"enqueueFails": {
			Method:          SquashAndMerge,
			MergeError:      errMergeQueueRequired,
			State:           pull.MergeQueueState{Enabled: true, HeadCommittedAt: testCommittedAt},
			Fail:            true,
			ExpectedError:   errMergeQueueRequired,
			ExpectedEnqueue: true,
		},
		"fastForwardOnly": {
			Method:        FastForwardOnly,
			MergeError:    errMergeQueueRequired,
			State:         pull.MergeQueueState{Enabled: true},
			ExpectedError: errMergeQueueRequired,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := &mutationRecorder{Fail: test.Fail}
			normal := &MockMerger{MergeError: test.MergeError}
			merger := NewMergeQueueMerger(normal, recorder.client(t))

			state := test.State
			state.PullRequestID = testPullRequestID
			pullCtx := &pulltest.MockPullContext{
				HeadSHAValue:       testHeadSHA,
				MergeQueueValue:    &state,
				MergeQueueErrValue: test.StateError,
			}

			sha, err := merger.Merge(context.Background(), pullCtx, test.Method, CommitMessage{})
			if test.ExpectedError == nil {
				require.NoError(t, err)
				assert.Equal(t, "deadbeef", sha)
			} else {
				assert.Equal(t, test.ExpectedError, err)
			}
			assert.Equal(t, 1, normal.MergeCount, "the wrapped merger must always try to merge first")

			if !test.ExpectedEnqueue {
				assert.Empty(t, recorder.Mutations, "pull request must not be added to the queue")
				return
			}
			require.Equal(t, []string{"enqueuePullRequest"}, recorder.Mutations)
			assert.Equal(t, testPullRequestID, recorder.Inputs[0]["pullRequestId"])
			assert.Equal(t, testHeadSHA, recorder.Inputs[0]["expectedHeadOid"], "the queue entry must name the commit that was evaluated")
		})
	}
}

func TestDequeueOutdatedPR(t *testing.T) {
	triggered := MergeConfig{Trigger: Signals{Labels: []string{"merge when ready"}}}

	tests := map[string]struct {
		Labels     []string
		State      pull.MergeQueueState
		StateError error
		Fail       bool

		ExpectedError   bool
		ExpectedDequeue bool
	}{
		"notQueued": {
			Labels: []string{"merge when ready"},
			State:  pull.MergeQueueState{Enabled: true, LastAddedAt: beforeCommit, HeadCommittedAt: testCommittedAt},
		},
		"queuedAtHead": {
			Labels: []string{"merge when ready"},
			State:  pull.MergeQueueState{Enabled: true, Queued: true, LastAddedAt: afterCommit, HeadCommittedAt: testCommittedAt},
		},
		"queuedAtOlderHead": {
			Labels:          []string{"merge when ready"},
			State:           pull.MergeQueueState{Enabled: true, Queued: true, LastAddedAt: beforeCommit, HeadCommittedAt: testCommittedAt},
			ExpectedDequeue: true,
		},
		"notTriggered": {
			State: pull.MergeQueueState{Enabled: true, Queued: true, LastAddedAt: beforeCommit, HeadCommittedAt: testCommittedAt},
		},
		"stateFails": {
			Labels:     []string{"merge when ready"},
			StateError: errors.New("failed to get merge queue state"),
		},
		"dequeueFails": {
			Labels:          []string{"merge when ready"},
			State:           pull.MergeQueueState{Enabled: true, Queued: true, LastAddedAt: beforeCommit, HeadCommittedAt: testCommittedAt},
			Fail:            true,
			ExpectedError:   true,
			ExpectedDequeue: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := &mutationRecorder{Fail: test.Fail}

			state := test.State
			state.PullRequestID = testPullRequestID
			pullCtx := &pulltest.MockPullContext{
				LabelValue:         test.Labels,
				MergeQueueValue:    &state,
				MergeQueueErrValue: test.StateError,
			}

			err := DequeueOutdatedPR(context.Background(), pullCtx, recorder.client(t), triggered)
			if test.ExpectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			if !test.ExpectedDequeue {
				assert.Empty(t, recorder.Mutations, "pull request must stay in the queue")
				return
			}
			require.Equal(t, []string{"dequeuePullRequest"}, recorder.Mutations)
			assert.Equal(t, testPullRequestID, recorder.Inputs[0]["id"])
		})
	}
}

func TestMergePRDoesNotDeleteQueuedHead(t *testing.T) {
	merger := &MockMerger{MergeError: ErrQueued}
	pullCtx := &pulltest.MockPullContext{
		MergeStateValue: &pull.MergeState{Closed: false, Mergeable: new(true)},
	}

	MergePR(context.Background(), pullCtx, merger, MergeConfig{Method: SquashAndMerge, DeleteAfterMerge: true})

	assert.Equal(t, 1, merger.MergeCount, "a queued pull request must not be merged again")
	assert.Equal(t, 0, merger.DeleteCount, "the head branch of a queued pull request must not be deleted")
}

func TestIsMergeQueueRequiredError(t *testing.T) {
	assert.True(t, isMergeQueueRequiredError(errMergeQueueRequired))
	assert.True(t, isMergeQueueRequiredError(errors.WithStack(errMergeQueueRequired)))
	assert.False(t, isMergeQueueRequiredError(methodNotAllowed("Base branch was modified. Review and try the merge again.")))
	assert.False(t, isMergeQueueRequiredError(errors.New("merge queue")))
	assert.False(t, isMergeQueueRequiredError(github.CheckResponse(&http.Response{
		StatusCode: http.StatusConflict,
		Body:       io.NopCloser(strings.NewReader(`{"message": "Changes must be made through the merge queue"}`)),
	})))
}
