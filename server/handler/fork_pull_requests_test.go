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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/bulldozer/pull"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type forkTestServer struct {
	client *github.Client
	lists  atomic.Int32
}

func newForkTestServer(t *testing.T) *forkTestServer {
	s := &forkTestServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v3/repos/owner/repo/pulls":
			s.lists.Add(1)
			_, _ = io.WriteString(w, "[]")
		case "/api/v3/repos/owner/repo/commits/sha/pulls":
			_, _ = io.WriteString(w, "[]")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	client, err := github.NewClient(github.WithEnterpriseURLs(srv.URL, srv.URL))
	require.NoError(t, err)
	s.client = client
	return s
}

func (s *forkTestServer) base(forks *pull.ForkPullRequestCache) Base {
	return Base{
		ClientCreator:        &staticClientCreator{client: s.client},
		ForkPullRequestCache: forks,
	}
}

func parseLogs(t *testing.T, logs *bytes.Buffer) []map[string]any {
	var entries []map[string]any
	for line := range bytes.Lines(logs.Bytes()) {
		var entry map[string]any
		require.NoError(t, json.Unmarshal(line, &entry))
		entries = append(entries, entry)
	}
	return entries
}

func TestPullRequestInvalidatesForkPullRequests(t *testing.T) {
	tests := map[string]struct {
		Action        string
		HeadRepoID    int64
		ExpectedLists int32
	}{
		"fork opened":                 {Action: "opened", HeadRepoID: 2, ExpectedLists: 2},
		"fork reopened":               {Action: "reopened", HeadRepoID: 2, ExpectedLists: 2},
		"fork synchronize":            {Action: "synchronize", HeadRepoID: 2, ExpectedLists: 2},
		"fork closed":                 {Action: "closed", HeadRepoID: 2, ExpectedLists: 2},
		"fork labeled":                {Action: "labeled", HeadRepoID: 2, ExpectedLists: 1},
		"same repository synchronize": {Action: "synchronize", HeadRepoID: 1, ExpectedLists: 1},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			srv := newForkTestServer(t)
			forks := pull.NewForkPullRequestCache(time.Hour)

			_, err := forks.GetOpenPullRequests(ctx, srv.client.PullRequests, "owner", "repo", "sha")
			require.NoError(t, err)

			h := &PullRequest{Base: srv.base(forks)}
			payload := fmt.Appendf(nil, `{
				"action": %q,
				"number": 1,
				"pull_request": {"number": 1, "head": {"repo": {"id": %d}}, "base": {"repo": {"id": 1}}},
				"repository": {"id": 1, "name": "repo", "owner": {"login": "owner"}},
				"installation": {"id": 1}
			}`, test.Action, test.HeadRepoID)
			_ = h.Handle(ctx, "pull_request", "delivery", payload)

			_, err = forks.GetOpenPullRequests(ctx, srv.client.PullRequests, "owner", "repo", "sha")
			require.NoError(t, err)
			assert.Equal(t, test.ExpectedLists, srv.lists.Load())
		})
	}
}

func TestCheckRunCachesForkPullRequests(t *testing.T) {
	var logs bytes.Buffer
	ctx := zerolog.New(&logs).Level(zerolog.InfoLevel).WithContext(context.Background())
	srv := newForkTestServer(t)
	h := &CheckRun{Base: srv.base(pull.NewForkPullRequestCache(time.Hour))}
	payload := []byte(`{
		"action": "completed",
		"check_run": {"name": "build", "conclusion": "success", "head_sha": "sha", "pull_requests": [], "check_suite": {"head_branch": null}},
		"repository": {"name": "repo", "owner": {"login": "owner"}},
		"installation": {"id": 1}
	}`)

	for range 2 {
		require.NoError(t, h.Handle(ctx, "check_run", "delivery", payload))
	}
	assert.Equal(t, int32(1), srv.lists.Load())

	entries := parseLogs(t, &logs)
	require.Len(t, entries, 2)
	for i, cached := range []bool{false, true} {
		assert.Equal(t, "build", entries[i]["check_run_name"])
		assert.Equal(t, "sha", entries[i]["sha"])
		assert.Equal(t, cached, entries[i]["cached"])
	}
}

func TestStatusCachesForkPullRequests(t *testing.T) {
	var logs bytes.Buffer
	ctx := zerolog.New(&logs).Level(zerolog.InfoLevel).WithContext(context.Background())
	srv := newForkTestServer(t)
	h := &Status{Base: srv.base(pull.NewForkPullRequestCache(time.Hour))}
	payload := []byte(`{
		"sha": "sha",
		"state": "success",
		"context": "ci/build",
		"branches": [],
		"repository": {"name": "repo", "owner": {"login": "owner"}},
		"installation": {"id": 1}
	}`)

	for range 2 {
		require.NoError(t, h.Handle(ctx, "status", "delivery", payload))
	}
	assert.Equal(t, int32(1), srv.lists.Load())

	entries := parseLogs(t, &logs)
	require.Len(t, entries, 2)
	for i, cached := range []bool{false, true} {
		assert.Equal(t, "ci/build", entries[i]["status_context"])
		assert.Equal(t, "sha", entries[i]["sha"])
		assert.Equal(t, cached, entries[i]["cached"])
		assert.Equal(t, float64(0), entries[i]["fork_pull_requests"])
	}
}
