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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/bulldozer/pull/pulltest"
	"github.com/shurcooL/githubv4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdatePRSkipsQueuedPullRequests(t *testing.T) {
	tests := map[string]struct {
		GraphQL         fakeGraphQL
		ExpectedUpdated bool
	}{
		"notQueued": {
			GraphQL:         fakeGraphQL{Enabled: true},
			ExpectedUpdated: true,
		},
		"queued": {
			GraphQL:         fakeGraphQL{Enabled: true, Queued: true},
			ExpectedUpdated: false,
		},
		"queryFails": {
			GraphQL:         fakeGraphQL{QueryError: true},
			ExpectedUpdated: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			graphql := test.GraphQL
			var merges int

			mux := http.NewServeMux()
			mux.Handle("POST /api/graphql", &graphql)
			mux.HandleFunc("GET /api/v3/repos/testorg/testrepo/compare/", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"behind_by": 1}`))
			})
			mux.HandleFunc("POST /api/v3/repos/testorg/testrepo/merges", func(w http.ResponseWriter, r *http.Request) {
				merges++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"sha": "deadbeef"}`))
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			client, err := github.NewClient(github.WithEnterpriseURLs(srv.URL, srv.URL))
			require.NoError(t, err)
			v4client := githubv4.NewEnterpriseClient(srv.URL+"/api/graphql", srv.Client())

			pullCtx := &pulltest.MockPullContext{
				OwnerValue:  "testorg",
				RepoValue:   "testrepo",
				NumberValue: 1,
			}
			pr := &github.PullRequest{
				State: new("open"),
				Head:  &github.PullRequestBranch{Ref: new("feature"), SHA: new(testHeadSHA)},
			}

			updated := UpdatePR(context.Background(), pullCtx, client, v4client, pr, UpdateConfig{}, "develop")
			assert.Equal(t, test.ExpectedUpdated, updated)
			assert.Len(t, graphql.Queries, 1, "the merge queue state must be checked before updating")
			if test.ExpectedUpdated {
				assert.Equal(t, 1, merges, "pull request was not updated")
			} else {
				assert.Equal(t, 0, merges, "a queued pull request must not be updated")
			}
		})
	}
}
