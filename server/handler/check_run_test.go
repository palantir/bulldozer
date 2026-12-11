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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestOpenPRPageSharingOption(t *testing.T) {
	for _, test := range []struct {
		name    string
		config  string
		env     string
		enabled bool
	}{
		{"default", "", "", true},
		{"disabled in config", "disable_share_open_pr_pages: true", "", false},
		{"enabled in config", "disable_share_open_pr_pages: false", "", true},
		{"disabled by environment", "", "true", false},
		{"environment enables sharing", "disable_share_open_pr_pages: true", "false", true},
		{"environment disables sharing", "disable_share_open_pr_pages: false", "true", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			const prefix = "TEST_BULLDOZER_OPTIONS_"
			if test.env != "" {
				t.Setenv(prefix+"DISABLE_SHARE_OPEN_PR_PAGES", test.env)
			}
			var options Options
			require.NoError(t, yaml.UnmarshalStrict([]byte(test.config), &options))
			options.SetValuesFromEnv(prefix)
			assert.Equal(t, test.enabled, options.OpenPRPageSharingEnabled())
		})
	}
}

func TestIsPassingCheckConclusion(t *testing.T) {
	for conclusion, expected := range map[string]bool{
		"success":         true,
		"neutral":         true,
		"skipped":         true,
		"failure":         false,
		"cancelled":       false,
		"timed_out":       false,
		"action_required": false,
		"stale":           false,
		"startup_failure": false,
		"":                false,
	} {
		assert.Equal(t, expected, isPassingCheckConclusion(conclusion), conclusion)
	}
}

func TestCheckRunIgnoresNonPassingConclusion(t *testing.T) {
	// A nil ClientCreator would panic if the handler tried to call GitHub.
	h := &CheckRun{}
	payload := []byte(`{
		"action": "completed",
		"check_run": {"conclusion": "failure", "head_sha": "abc", "pull_requests": [{"number": 1}]},
		"repository": {"name": "repo", "owner": {"login": "owner"}},
		"installation": {"id": 1}
	}`)

	require.NoError(t, h.Handle(context.Background(), "check_run", "delivery", payload))
}
