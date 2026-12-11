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

package handler

import (
	"context"

	"github.com/google/go-github/v93/github"
	"github.com/palantir/bulldozer/bulldozer"
	"github.com/palantir/bulldozer/pull"
	"github.com/palantir/go-githubapp/githubapp"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
)

type Base struct {
	githubapp.ClientCreator

	ConfigFetcher            *ConfigFetcher
	PushRestrictionUserToken string
	DisableUpdateFeature     bool
}

func (b *Base) FetchConfigForPR(ctx context.Context, client *github.Client, pr *github.PullRequest) (*bulldozer.Config, error) {
	owner := pr.GetBase().GetRepo().GetOwner().GetLogin()
	repo := pr.GetBase().GetRepo().GetName()
	ref := pr.GetBase().GetRef()
	return b.FetchConfig(ctx, client, owner, repo, ref)
}

func (b *Base) FetchConfig(ctx context.Context, client *github.Client, owner, repo, ref string) (*bulldozer.Config, error) {
	logger := zerolog.Ctx(ctx)

	fc := b.ConfigFetcher.Config(ctx, client, owner, repo, ref)
	switch {
	case fc.LoadError != nil:
		return nil, errors.Wrapf(fc.LoadError, "failed to load configuration: %s: %s", fc.Source, fc.Path)

	case fc.ParseError != nil:
		logger.Warn().Msgf("Invalid configuration in %s: %s", fc.Source, fc.Path)
		return nil, nil

	case fc.Config == nil:
		logger.Debug().Msg("No configuration defined for repository")
		return nil, nil
	}

	return fc.Config, nil
}

func (b *Base) ProcessPullRequest(ctx context.Context, pullCtx pull.Context, client *github.Client, installationID int64, config *bulldozer.Config, pr *github.PullRequest) error {
	logger := zerolog.Ctx(ctx)

	if config == nil {
		logger.Debug().Msg("ProcessPullRequest: returning immediately due to nil config")
		return nil
	}

	shouldMerge, err := bulldozer.ShouldMergePR(ctx, pullCtx, config.Merge)
	if err != nil {
		return errors.Wrap(err, "unable to determine merge status")
	}
	if shouldMerge {
		merger, err := b.newMerger(client, installationID)
		if err != nil {
			return err
		}
		bulldozer.MergePR(ctx, pullCtx, merger, config.Merge)
	}

	return nil
}

// newMerger returns a Merger that merges as the app, or as the owner of
// PushRestrictionUserToken on branches with push restrictions. Each identity
// adds pull requests to merge queues itself.
func (b *Base) newMerger(client *github.Client, installationID int64) (bulldozer.Merger, error) {
	v4client, err := b.NewInstallationV4Client(installationID)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create github v4 client")
	}
	merger := bulldozer.NewMergeQueueMerger(bulldozer.NewGitHubMerger(client), v4client)

	if b.PushRestrictionUserToken == "" {
		return merger, nil
	}

	tokenClient, err := b.NewTokenClient(b.PushRestrictionUserToken)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create token client")
	}
	tokenV4Client, err := b.NewTokenV4Client(b.PushRestrictionUserToken)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create token v4 client")
	}
	restricted := bulldozer.NewMergeQueueMerger(bulldozer.NewGitHubMerger(tokenClient), tokenV4Client)
	return bulldozer.NewPushRestrictionMerger(merger, restricted), nil
}

func (b *Base) UpdatePullRequest(ctx context.Context, pullCtx pull.Context, client *github.Client, installationID int64, config *bulldozer.Config, pr *github.PullRequest, baseRef string) (bool, error) {
	logger := zerolog.Ctx(ctx)

	if config == nil {
		logger.Debug().Msg("UpdatePullRequest: returning immediately due to nil config")
		return false, nil
	}

	shouldUpdate, err := bulldozer.ShouldUpdatePR(ctx, pullCtx, config.Update)
	if err != nil {
		return false, errors.Wrap(err, "unable to determine update status")
	}

	didUpdatePR := false

	if shouldUpdate {
		v4client, err := b.NewInstallationV4Client(installationID)
		if err != nil {
			return false, errors.Wrap(err, "failed to create github v4 client")
		}
		didUpdatePR = bulldozer.UpdatePR(ctx, pullCtx, client, v4client, pr, config.Update, baseRef)
	}

	return didUpdatePR, nil
}
