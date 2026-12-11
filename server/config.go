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

package server

import (
	"os"
	"strings"

	"github.com/c2h5oh/datasize"
	"github.com/palantir/bulldozer/server/handler"
	"github.com/palantir/go-baseapp/appmetrics/emitter/datadog"
	"github.com/palantir/go-baseapp/appmetrics/emitter/prometheus"
	"github.com/palantir/go-baseapp/baseapp"
	"github.com/palantir/go-githubapp/githubapp"
	"github.com/pkg/errors"
	"gopkg.in/yaml.v2"
)

const (
	DefaultEnvPrefix = "BULLDOZER_"
)

type Config struct {
	Server     baseapp.HTTPConfig `yaml:"server"`
	Github     githubapp.Config   `yaml:"github"`
	Options    handler.Options    `yaml:"options"`
	Logging    LoggingConfig      `yaml:"logging"`
	Datadog    datadog.Config     `yaml:"datadog"`
	Prometheus prometheus.Config  `yaml:"prometheus"`
	Cache      CacheConfig        `yaml:"cache"`
	Workers    WorkerConfig       `yaml:"workers"`
}

type LoggingConfig struct {
	Level string `yaml:"level"`
	Text  bool   `yaml:"text"`
}

type CacheConfig struct {
	MaxSize datasize.ByteSize `yaml:"max_size"`
}

type WorkerConfig struct {
	Workers   int `yaml:"workers"`
	QueueSize int `yaml:"queue_size"`
}

func ParseConfig(bytes []byte) (*Config, error) {
	var c Config
	if err := yaml.UnmarshalStrict(bytes, &c); err != nil {
		return nil, errors.Wrapf(err, "failed unmarshaling yaml")
	}

	c.Github.SetValuesFromEnv("")
	if c.Github.V4APIURL == "" {
		// Older configurations do not set this because bulldozer did not use
		// the v4 API before it supported merge queues
		c.Github.V4APIURL = v4APIURL(c.Github.V3APIURL)
	}

	envPrefix := DefaultEnvPrefix
	if v, ok := os.LookupEnv("BULLDOZER_ENV_PREFIX"); ok {
		envPrefix = v
	}
	c.Server.SetValuesFromEnv(envPrefix)

	c.Options.SetValuesFromEnv(envPrefix + "OPTIONS_")

	return &c, nil
}

// v4APIURL derives the GraphQL API URL from the REST API URL: GitHub.com
// serves it at https://api.github.com/graphql and GitHub Enterprise Server at
// https://github.example.com/api/graphql.
func v4APIURL(v3APIURL string) string {
	if v3APIURL == "" {
		return "https://api.github.com/graphql"
	}
	return strings.TrimSuffix(strings.TrimSuffix(v3APIURL, "/"), "/v3") + "/graphql"
}
