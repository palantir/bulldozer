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

// fakeGraphQL answers the merge queue query and the enqueue mutation and
// records the variables of the requests it receives.
type fakeGraphQL struct {
	Enabled      bool
	Queued       bool
	RemovedAt    string // when the pull request was last removed from the queue
	CommittedAt  string // when the head commit was committed, empty if unknown
	QueryError   bool
	EnqueueError bool

	Queries   []map[string]any
	Mutations []map[string]any
}

func (f *fakeGraphQL) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if strings.HasPrefix(req.Query, "mutation") {
		f.Mutations = append(f.Mutations, req.Variables)
		if f.EnqueueError {
			_, _ = w.Write([]byte(`{"data": {"enqueuePullRequest": null}, "errors": [{"type": "FORBIDDEN", "message": "Resource not accessible by integration"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data": {"enqueuePullRequest": {"clientMutationId": null}}}`))
		return
	}

	f.Queries = append(f.Queries, req.Variables)
	if f.QueryError {
		_, _ = w.Write([]byte(`{"data": null, "errors": [{"message": "Field 'isMergeQueueEnabled' doesn't exist on type 'PullRequest'"}]}`))
		return
	}
	removals, head := `[]`, `null`
	if f.RemovedAt != "" {
		removals = fmt.Sprintf(`[{"createdAt": %q}]`, f.RemovedAt)
	}
	if f.CommittedAt != "" {
		head = fmt.Sprintf(`{"committedDate": %q}`, f.CommittedAt)
	}
	_, _ = fmt.Fprintf(w, `{"data": {"repository": {"pullRequest": {"id": %q, "isMergeQueueEnabled": %t, "isInMergeQueue": %t, "timelineItems": {"nodes": %s}}, "head": %s}}}`,
		testPullRequestID, f.Enabled, f.Queued, removals, head)
}

func newTestV4Client(t *testing.T, handler http.Handler) *githubv4.Client {
	srv := httptest.NewServer(handler)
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
		GraphQL    fakeGraphQL

		ExpectedError     error
		ExpectedQueries   int
		ExpectedMutations int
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
			Method:            SquashAndMerge,
			MergeError:        errMergeQueueRequired,
			GraphQL:           fakeGraphQL{Enabled: true},
			ExpectedError:     ErrQueued,
			ExpectedQueries:   1,
			ExpectedMutations: 1,
		},
		"alreadyQueued": {
			Method:          SquashAndMerge,
			MergeError:      errMergeQueueRequired,
			GraphQL:         fakeGraphQL{Enabled: true, Queued: true},
			ExpectedError:   ErrQueued,
			ExpectedQueries: 1,
		},
		"removedAtHead": {
			Method:          SquashAndMerge,
			MergeError:      errMergeQueueRequired,
			GraphQL:         fakeGraphQL{Enabled: true, RemovedAt: "2026-11-05T13:05:14Z", CommittedAt: "2026-11-05T12:41:09Z"},
			ExpectedError:   errMergeQueueRequired,
			ExpectedQueries: 1,
		},
		"removedHeadUnknown": {
			Method:          SquashAndMerge,
			MergeError:      errMergeQueueRequired,
			GraphQL:         fakeGraphQL{Enabled: true, RemovedAt: "2026-11-05T13:05:14Z"},
			ExpectedError:   errMergeQueueRequired,
			ExpectedQueries: 1,
		},
		"newCommitSinceRemoval": {
			Method:            SquashAndMerge,
			MergeError:        errMergeQueueRequired,
			GraphQL:           fakeGraphQL{Enabled: true, RemovedAt: "2026-11-05T13:05:14Z", CommittedAt: "2026-11-05T13:31:52Z"},
			ExpectedError:     ErrQueued,
			ExpectedQueries:   1,
			ExpectedMutations: 1,
		},
		"queueNotEnabled": {
			Method:          SquashAndMerge,
			MergeError:      errMergeQueueRequired,
			ExpectedError:   errMergeQueueRequired,
			ExpectedQueries: 1,
		},
		"queryFails": {
			Method:          SquashAndMerge,
			MergeError:      errMergeQueueRequired,
			GraphQL:         fakeGraphQL{QueryError: true},
			ExpectedError:   errMergeQueueRequired,
			ExpectedQueries: 1,
		},
		"enqueueFails": {
			Method:            SquashAndMerge,
			MergeError:        errMergeQueueRequired,
			GraphQL:           fakeGraphQL{Enabled: true, EnqueueError: true},
			ExpectedError:     errMergeQueueRequired,
			ExpectedQueries:   1,
			ExpectedMutations: 1,
		},
		"fastForwardOnly": {
			Method:        FastForwardOnly,
			MergeError:    errMergeQueueRequired,
			GraphQL:       fakeGraphQL{Enabled: true},
			ExpectedError: errMergeQueueRequired,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			graphql := test.GraphQL
			v4client := newTestV4Client(t, &graphql)

			normal := &MockMerger{MergeError: test.MergeError}
			merger := NewMergeQueueMerger(normal, v4client)

			pullCtx := &pulltest.MockPullContext{
				OwnerValue:   "testorg",
				RepoValue:    "testrepo",
				NumberValue:  1,
				HeadSHAValue: testHeadSHA,
			}

			sha, err := merger.Merge(context.Background(), pullCtx, test.Method, CommitMessage{})
			if test.ExpectedError == nil {
				require.NoError(t, err)
				assert.Equal(t, "deadbeef", sha)
			} else {
				assert.Equal(t, test.ExpectedError, err)
			}

			assert.Equal(t, 1, normal.MergeCount, "the wrapped merger must always try to merge first")
			require.Len(t, graphql.Queries, test.ExpectedQueries, "unexpected number of merge queue queries")
			for _, vars := range graphql.Queries {
				assert.Equal(t, map[string]any{
					"owner":  "testorg",
					"name":   "testrepo",
					"number": float64(1),
					"head":   testHeadSHA,
				}, vars, "the merge queue query must ask about the evaluated pull request")
			}
			require.Len(t, graphql.Mutations, test.ExpectedMutations, "unexpected number of enqueue mutations")

			if test.ExpectedMutations > 0 {
				input, ok := graphql.Mutations[0]["input"].(map[string]any)
				require.True(t, ok, "enqueue mutation has no input")
				assert.Equal(t, testPullRequestID, input["pullRequestId"])
				assert.Equal(t, testHeadSHA, input["expectedHeadOid"],
					"the queue entry must name the commit that was evaluated")
			}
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

func TestGetMergeQueueState(t *testing.T) {
	tests := map[string]struct {
		GraphQL  fakeGraphQL
		Expected mergeQueueState
	}{
		"neverQueued": {
			GraphQL:  fakeGraphQL{Enabled: true, CommittedAt: "2026-11-05T12:41:09Z"},
			Expected: mergeQueueState{ID: testPullRequestID, Enabled: true},
		},
		"queued": {
			GraphQL:  fakeGraphQL{Enabled: true, Queued: true, CommittedAt: "2026-11-05T12:41:09Z"},
			Expected: mergeQueueState{ID: testPullRequestID, Enabled: true, Queued: true},
		},
		"removedAfterHeadCommit": {
			GraphQL:  fakeGraphQL{Enabled: true, RemovedAt: "2026-11-05T13:05:14Z", CommittedAt: "2026-11-05T12:41:09Z"},
			Expected: mergeQueueState{ID: testPullRequestID, Enabled: true, RemovedSinceHeadCommit: true},
		},
		"removedBeforeHeadCommit": {
			GraphQL:  fakeGraphQL{Enabled: true, RemovedAt: "2026-11-05T13:05:14Z", CommittedAt: "2026-11-05T13:31:52Z"},
			Expected: mergeQueueState{ID: testPullRequestID, Enabled: true},
		},
		"removedHeadUnknown": {
			GraphQL:  fakeGraphQL{Enabled: true, RemovedAt: "2026-11-05T13:05:14Z"},
			Expected: mergeQueueState{ID: testPullRequestID, Enabled: true, RemovedSinceHeadCommit: true},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			graphql := test.GraphQL
			pullCtx := &pulltest.MockPullContext{OwnerValue: "testorg", RepoValue: "testrepo", NumberValue: 1, HeadSHAValue: testHeadSHA}

			state, err := getMergeQueueState(context.Background(), newTestV4Client(t, &graphql), pullCtx)
			require.NoError(t, err)
			assert.Equal(t, test.Expected, *state)
		})
	}

	t.Run("noClient", func(t *testing.T) {
		_, err := getMergeQueueState(context.Background(), nil, &pulltest.MockPullContext{})
		assert.Error(t, err)
	})
}
