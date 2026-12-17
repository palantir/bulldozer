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

package server

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestV4APIURL(t *testing.T) {
	for v3APIURL, expected := range map[string]string{
		"":                                   "https://api.github.com/graphql",
		"https://api.github.com":             "https://api.github.com/graphql",
		"https://api.github.com/":            "https://api.github.com/graphql",
		"https://github.example.com/api/v3":  "https://github.example.com/api/graphql",
		"https://github.example.com/api/v3/": "https://github.example.com/api/graphql",
	} {
		assert.Equal(t, expected, v4APIURL(v3APIURL), v3APIURL)
	}
}

func TestParseConfigV4APIURL(t *testing.T) {
	// Environment variables override the configuration file, even when empty
	for _, name := range []string{"GITHUB_V3_API_URL", "GITHUB_V4_API_URL"} {
		if value, ok := os.LookupEnv(name); ok {
			require.NoError(t, os.Unsetenv(name))
			t.Cleanup(func() { _ = os.Setenv(name, value) })
		}
	}

	c, err := ParseConfig([]byte("github:\n  v3_api_url: https://github.example.com/api/v3\n"))
	require.NoError(t, err)
	assert.Equal(t, "https://github.example.com/api/graphql", c.Github.V4APIURL, "unset v4 URL must be derived from the v3 URL")

	c, err = ParseConfig([]byte("github:\n  v3_api_url: https://github.example.com/api/v3\n  v4_api_url: https://graphql.example.com\n"))
	require.NoError(t, err)
	assert.Equal(t, "https://graphql.example.com", c.Github.V4APIURL, "configured v4 URL must be kept")
}
