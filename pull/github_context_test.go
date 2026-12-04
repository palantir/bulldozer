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
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	protectionPath = "/repos/o/r/branches/main/protection"
	rulesPath      = "/repos/o/r/rules/branches/main"
)

func newTestContext(t *testing.T, mux *http.ServeMux) *GithubContext {
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	baseURL := srv.URL + "/"
	client, err := github.NewClient(github.WithURLs(&baseURL, nil))
	require.NoError(t, err)

	pr := &github.PullRequest{
		Number: new(1),
		Base: &github.PullRequestBranch{
			Ref: new("main"),
			Repo: &github.Repository{
				Name:  new("r"),
				Owner: &github.User{Login: new("o")},
			},
		},
	}
	return NewGithubContext(client, pr).(*GithubContext)
}

func respond(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

func TestRequiredStatuses(t *testing.T) {
	notFound := respond(http.StatusNotFound, `{"message":"Not Found"}`)
	noRules := respond(http.StatusOK, `[]`)
	protection := func(contexts string) http.HandlerFunc {
		return respond(http.StatusOK, `{"required_status_checks":{"contexts":`+contexts+`}}`)
	}
	rule := func(checks string) string {
		return `{"type":"required_status_checks","parameters":{"required_status_checks":` + checks + `}}`
	}

	tests := map[string]struct {
		protection http.HandlerFunc
		rules      http.HandlerFunc
		expected   []string
		wantErr    bool
	}{
		"branch protection only": {
			protection: protection(`["a","b"]`),
			rules:      noRules,
			expected:   []string{"a", "b"},
		},
		"rulesets only": {
			protection: notFound,
			rules:      respond(http.StatusOK, `[`+rule(`[{"context":"x"},{"context":"y"}]`)+`]`),
			expected:   []string{"x", "y"},
		},
		"branch protection and rulesets": {
			protection: protection(`["a","b"]`),
			rules: respond(http.StatusOK, `[`+
				rule(`[{"context":"b"},{"context":"c"}]`)+`,`+
				rule(`[{"context":"c"},{"context":"d"}]`)+`]`),
			expected: []string{"a", "b", "b", "c", "c", "d"},
		},
		"rulesets not supported": {
			protection: protection(`["a"]`),
			rules:      notFound,
			expected:   []string{"a"},
		},
		"nothing required": {
			protection: notFound,
			rules:      noRules,
			expected:   nil,
		},
		"rules error": {
			protection: protection(`["a"]`),
			rules:      respond(http.StatusInternalServerError, `{"message":"boom"}`),
			wantErr:    true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc(protectionPath, test.protection)
			mux.HandleFunc(rulesPath, test.rules)
			ghc := newTestContext(t, mux)

			statuses, err := ghc.RequiredStatuses(context.Background())
			if test.wantErr {
				assert.ErrorContains(t, err, "cannot get branch rules")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.expected, statuses)
		})
	}
}

func TestRequiredStatusesPaginatesRules(t *testing.T) {
	calls := 0
	mux := http.NewServeMux()
	mux.HandleFunc(protectionPath, respond(http.StatusOK, `{"required_status_checks":{"contexts":["a"]}}`))
	mux.HandleFunc(rulesPath, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"c"}]}}]`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?page=2>; rel="next"`, r.Host, rulesPath))
		fmt.Fprint(w, `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"b"}]}}]`)
	})
	ghc := newTestContext(t, mux)

	statuses, err := ghc.RequiredStatuses(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c"}, statuses)
	assert.Equal(t, 2, calls)

	// second call uses the cached rules
	_, err = ghc.RequiredStatuses(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
}
