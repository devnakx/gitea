// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package doctor

import (
	"context"
	"fmt"
	"strings"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/repostats"
	"gitea.dev/modules/container"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"

	"xorm.io/builder"
)

func iterateRepositories(ctx context.Context, each func(*repo_model.Repository) error) error {
	err := db.Iterate(
		ctx,
		builder.Gt{"id": 0},
		func(ctx context.Context, bean *repo_model.Repository) error {
			return each(bean)
		},
	)
	return err
}

func checkHooks(ctx context.Context, logger log.Logger, autofix bool) error {
	if err := iterateRepositories(ctx, func(repo *repo_model.Repository) error {
		results, err := git.CheckDelegateHooks(ctx, repo)
		if err != nil {
			logger.Critical("Unable to check delegate hooks for repo %-v. ERROR: %v", repo, err)
			return fmt.Errorf("Unable to check delegate hooks for repo %-v. ERROR: %w", repo, err)
		}
		if len(results) > 0 && autofix {
			logger.Warn("Regenerated hooks for %s", repo.FullName())
			if err := git.CreateDelegateHooks(ctx, repo); err != nil {
				logger.Critical("Unable to recreate delegate hooks for %-v. ERROR: %v", repo, err)
				return fmt.Errorf("Unable to recreate delegate hooks for %-v. ERROR: %w", repo, err)
			}
		}
		for _, result := range results {
			logger.Warn(result)
		}
		return nil
	}); err != nil {
		logger.Critical("Errors noted whilst checking delegate hooks.")
		return err
	}
	return nil
}

func checkUserStarNum(ctx context.Context, logger log.Logger, autofix bool) error {
	if autofix {
		if err := repostats.DoctorUserStarNum(ctx); err != nil {
			logger.Critical("Unable update User Stars numbers")
			return err
		}
		logger.Info("Updated User Stars numbers.")
	} else {
		logger.Info("No check available for User Stars numbers (skipped)")
	}
	return nil
}

func checkCommitGraph(ctx context.Context, logger log.Logger, autofix bool) error {
	numRepos := 0
	numNeedUpdate := 0
	numWritten := 0
	if err := iterateRepositories(ctx, func(repo *repo_model.Repository) error {
		numRepos++

		commitGraphExists := func() (bool, error) {
			// Check commit-graph exists
			commitGraphFile := `objects/info/commit-graph`
			isExist, err := git.IsRepoFileExist(ctx, repo, commitGraphFile)
			if err != nil {
				logger.Error("Unable to check if %s exists. Error: %v", commitGraphFile, err)
				return false, err
			}

			if !isExist {
				commitGraphsDir := `objects/info/commit-graphs`
				isExist, err = git.IsRepoDirExist(ctx, repo, commitGraphsDir)
				if err != nil {
					logger.Error("Unable to check if %s exists. Error: %v", commitGraphsDir, err)
					return false, err
				}
			}
			return isExist, nil
		}

		isExist, err := commitGraphExists()
		if err != nil {
			return err
		}
		if !isExist {
			numNeedUpdate++
			if autofix {
				if err := git.WriteCommitGraph(ctx, repo); err != nil {
					logger.Error("Unable to write commit-graph in %s. Error: %v", repo.FullName(), err)
					return err
				}
				isExist, err := commitGraphExists()
				if err != nil {
					return err
				}
				if isExist {
					numWritten++
					logger.Info("Commit-graph written:    %s", repo.FullName())
				} else {
					logger.Warn("No commit-graph written: %s", repo.FullName())
				}
			}
		}
		return nil
	}); err != nil {
		logger.Critical("Unable to checkCommitGraph: %v", err)
		return err
	}

	if autofix {
		logger.Info("Wrote commit-graph files for %d of %d repositories.", numWritten, numRepos)
	} else {
		logger.Info("Checked %d repositories, %d without commit-graphs.", numRepos, numNeedUpdate)
	}

	return nil
}

func init() {
	Register(&Check{
		Title:     "Check if hook files are up-to-date and executable",
		Name:      "hooks",
		IsDefault: false,
		Run:       checkHooks,
		Priority:  6,
	})
	Register(&Check{
		Title:     "Recalculate Stars number for all user",
		Name:      "recalculate-stars-number",
		IsDefault: false,
		Run:       checkUserStarNum,
		Priority:  6,
	})
	Register(&Check{
		Title:     "Check commit-graphs",
		Name:      "check-commit-graphs",
		IsDefault: false,
		Run:       checkCommitGraph,
		Priority:  9,
	})
	Register(&Check{
		Title:     "Prune force-pushed commits from activity feeds",
		Name:      "prune-force-pushed-actions",
		IsDefault: false,
		Run:       pruneForcePushedActions,
		Priority:  9,
	})
}

func pruneForcePushedActions(ctx context.Context, logger log.Logger, autofix bool) error {
	var totalAffected, affectedRepos int64
	if err := iterateRepositories(ctx, func(repo *repo_model.Repository) error {
		affected, err := pruneRepoForcePushedActions(ctx, logger, repo, autofix)
		if err != nil {
			return err
		}
		if affected > 0 {
			totalAffected += affected
			affectedRepos++
		}
		return nil
	}); err != nil {
		logger.Critical("Unable to pruneForcePushedActions: %v", err)
		return err
	}

	if autofix {
		logger.Info("Pruned %d activity entries across %d repositories.", totalAffected, affectedRepos)
	} else {
		logger.Info("Found %d activity entries across %d repositories to prune (run with --fix to apply).", totalAffected, affectedRepos)
	}
	return nil
}

func pruneRepoForcePushedActions(ctx context.Context, logger log.Logger, repo *repo_model.Repository, autofix bool) (int64, error) {
	if repo.IsEmpty {
		return 0, nil
	}

	refNames, err := activities_model.FindActivePushActionRefNames(ctx, repo.ID)
	if err != nil {
		return 0, err
	}
	if len(refNames) == 0 {
		return 0, nil
	}

	branches := make(container.Set[string])
	for _, refName := range refNames {
		if refName == "" {
			continue
		}
		ref := git.RefName(refName)
		if strings.HasPrefix(refName, "refs/") && !ref.IsBranch() {
			continue
		}
		branches.Add(strings.TrimPrefix(refName, git.BranchPrefix))
	}
	if len(branches) == 0 {
		return 0, nil
	}

	gitRepo, err := git.OpenRepository(ctx, repo)
	if err != nil {
		logger.Warn("Unable to open repository %s: %v", repo.FullName(), err)
		return 0, nil
	}
	defer gitRepo.Close()

	var repoAffected int64
	for branchName := range branches {
		headCommitID, err := gitRepo.GetBranchCommitID(ctx, branchName)
		if git.IsErrNotExist(err) {
			continue // keep activity entries for deleted branches
		}
		if err != nil {
			logger.Warn("Unable to get branch %s commit ID in %s: %v", branchName, repo.FullName(), err)
			continue
		}

		checked := make(map[string]bool)
		isOverwritten := func(sha string) bool {
			if res, ok := checked[sha]; ok {
				return res
			}
			isAncestor, err := gitRepo.IsCommitAncestor(ctx, sha, headCommitID)
			if err != nil {
				logger.Warn("Unable to check commit %s against %s in %s: %v", sha, headCommitID, repo.FullName(), err)
				return false
			}
			checked[sha] = !isAncestor
			return !isAncestor
		}

		affected, err := activities_model.PrunePushCommitActions(ctx, repo.ID, git.BranchPrefix+branchName, isOverwritten, !autofix)
		if err != nil {
			return repoAffected, err
		}
		repoAffected += affected
	}

	return repoAffected, nil
}
