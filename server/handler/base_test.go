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

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/bulldozer/bulldozer"
	"github.com/palantir/bulldozer/pull"
	"github.com/palantir/bulldozer/pull/pulltest"
	"github.com/shurcooL/githubv4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mergeQueueGitHub is a GitHub API for one identity on a branch that requires
// a merge queue: it rejects direct merges and accepts enqueue mutations.
type mergeQueueGitHub struct {
	t *testing.T

	Merges   int
	Enqueues int
}

func (g *mergeQueueGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method + " " + r.URL.Path {
	case "PUT /api/v3/repos/testorg/testrepo/pulls/1/merge":
		g.Merges++
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"message": "Repository rule violations found\n\nChanges must be made through the merge queue\n\n"}`))

	case "POST /api/graphql":
		var req struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.HasPrefix(req.Query, "mutation") {
			g.Enqueues++
			_, _ = w.Write([]byte(`{"data": {"enqueuePullRequest": {"clientMutationId": null}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data": {"repository": {"pullRequest": {"id": "PR_kwDOtest", "isMergeQueueEnabled": true, "isInMergeQueue": false, "timelineItems": {"nodes": []}}, "head": null}}}`))

	default:
		g.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

func (g *mergeQueueGitHub) clients(t *testing.T) (*github.Client, *githubv4.Client) {
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)

	client, err := github.NewClient(github.WithEnterpriseURLs(srv.URL, srv.URL))
	require.NoError(t, err)
	return client, githubv4.NewEnterpriseClient(srv.URL+"/api/graphql", srv.Client())
}

func TestProcessPullRequestUsesMergeQueue(t *testing.T) {
	tests := map[string]struct {
		Labels           []string
		PushRestrictions bool

		ExpectedApp       mergeQueueGitHub
		ExpectedToken     mergeQueueGitHub
		ExpectedV4Clients int
	}{
		"notTriggered": {},
		"app": {
			Labels:            []string{"merge when ready"},
			ExpectedApp:       mergeQueueGitHub{Merges: 1, Enqueues: 1},
			ExpectedV4Clients: 2,
		},
		"pushRestrictions": {
			Labels:            []string{"merge when ready"},
			PushRestrictions:  true,
			ExpectedToken:     mergeQueueGitHub{Merges: 1, Enqueues: 1},
			ExpectedV4Clients: 2,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			app := &mergeQueueGitHub{t: t}
			token := &mergeQueueGitHub{t: t}
			cc := &staticClientCreator{}
			cc.client, cc.v4client = app.clients(t)
			cc.tokenClient, cc.tokenV4client = token.clients(t)

			b := &Base{ClientCreator: cc, PushRestrictionUserToken: "token"}
			config := &bulldozer.Config{
				Version: 1,
				Merge: bulldozer.MergeConfig{
					Trigger:                bulldozer.Signals{Labels: []string{"merge when ready"}},
					Method:                 bulldozer.SquashAndMerge,
					AllowMergeWithNoChecks: true,
				},
			}
			pullCtx := &pulltest.MockPullContext{
				OwnerValue:            "testorg",
				RepoValue:             "testrepo",
				NumberValue:           1,
				HeadSHAValue:          "8dd53b0e5c0d0a1b6b3c9e2f4a7d8c1e0f9b2a3c",
				LabelValue:            test.Labels,
				PushRestrictionsValue: test.PushRestrictions,
				MergeStateValue:       &pull.MergeState{Mergeable: new(true)},
			}

			err := b.ProcessPullRequest(context.Background(), pullCtx, cc.client, 1, config, &github.PullRequest{})
			require.NoError(t, err)

			assert.Equal(t, test.ExpectedApp.Merges, app.Merges, "unexpected merges by the app")
			assert.Equal(t, test.ExpectedApp.Enqueues, app.Enqueues, "unexpected enqueues by the app")
			assert.Equal(t, test.ExpectedToken.Merges, token.Merges, "unexpected merges by the token user")
			assert.Equal(t, test.ExpectedToken.Enqueues, token.Enqueues, "unexpected enqueues by the token user")
			assert.Equal(t, test.ExpectedV4Clients, cc.v4clients, "v4 clients must only be created to merge")
		})
	}
}
