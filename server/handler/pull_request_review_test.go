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
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPullRequestReviewEventsReloadPullRequest(t *testing.T) {
	for _, tc := range []struct {
		event  string
		action string
	}{
		{"pull_request_review", "submitted"},
		{"pull_request_review_thread", "resolved"},
		{"pull_request_review_thread", "unresolved"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			requests := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.Method + " " + r.URL.Path
				http.NotFound(w, r)
			}))
			defer srv.Close()

			client, err := github.NewClient(github.WithEnterpriseURLs(srv.URL, srv.URL))
			require.NoError(t, err)
			h := &PullRequestReview{Base: Base{ClientCreator: &staticClientCreator{client: client}}}
			require.Contains(t, h.Handles(), tc.event)

			payload := fmt.Appendf(nil, `{
				"action": "%s",
				"pull_request": {"number": 42},
				"repository": {"name": "repo", "owner": {"login": "owner"}},
				"installation": {"id": 1}
			}`, tc.action)

			// Stop at the 404 so no configuration or merge operations are attempted.
			err = h.Handle(context.Background(), tc.event, "delivery", payload)
			require.ErrorContains(t, err, "failed to get pull request owner/repo#42")
			assert.Equal(t, "GET /api/v3/repos/owner/repo/pulls/42", <-requests)
		})
	}
}
