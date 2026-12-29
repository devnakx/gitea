// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"path/filepath"
	"testing"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/git"
	"gitea.dev/modules/json"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPushQueueRenamedRepository(t *testing.T) {
	unittest.PrepareTestEnv(t)
	update := repo_module.PushUpdateOptions{RepoID: 1, RepoUserName: "user2", RepoName: "old-name", RefFullName: git.NotesRef}
	assert.NoError(t, pushQueueHandleUpdates([]*repo_module.PushUpdateOptions{&update}))

	update.RepoID, update.RepoName = 0, "repo1"
	assert.NoError(t, pushQueueHandleUpdates([]*repo_module.PushUpdateOptions{&update}))
}

func TestCleanupForcePushedActions(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	require.NoError(t, db.TruncateBeans(t.Context(), &activities_model.Action{}))

	tmpRoot := t.TempDir()
	defer test.MockVariableValue(&setting.RepoRootPath, tmpRoot)()

	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	repo.OwnerName = "user2"
	repo.Name = "force-push-test"
	repo.ObjectFormatName = "sha1"

	require.NoError(t, git.InitRepository(t.Context(), repo, "sha1", "main"))
	gitRepo, err := git.OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	defer gitRepo.Close()

	commitFile := func(msg, content, from string) string {
		t.Helper()
		require.NoError(t, git.ForceFastImport(t.Context(), gitRepo, []git.FastImportCommand{{
			Ref:     "refs/heads/main",
			From:    from,
			Message: msg,
			Files:   []git.FastImportFile{{Mode: git.EntryModeBlob, Path: "file.txt", Content: content}},
		}}))
		sha, err := gitRepo.GetBranchCommitID(t.Context(), "main")
		require.NoError(t, err)
		return sha
	}

	shaA := commitFile("commit A", "a", "")
	shaB := commitFile("commit B", "b", shaA)
	shaC := commitFile("commit C", "c", shaA)

	// Missing commit SHA should return (false, nil) instead of an error.
	isAnc, err := gitRepo.IsCommitAncestor(t.Context(), "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", shaC)
	require.NoError(t, err)
	assert.False(t, isAnc)

	marshal := func(pc *repo_module.PushCommits) string {
		data, err := json.Marshal(pc)
		require.NoError(t, err)
		return string(data)
	}
	insert := func(content string) *activities_model.Action {
		act := &activities_model.Action{
			UserID:    2,
			ActUserID: 2,
			RepoID:    repo.ID,
			OpType:    activities_model.ActionCommitRepo,
			RefName:   "refs/heads/main",
			Content:   content,
		}
		require.NoError(t, db.Insert(t.Context(), act))
		return act
	}

	onlyB := insert(marshal(&repo_module.PushCommits{
		Commits:    []*repo_module.PushCommit{{Sha1: shaB, Message: "commit B"}},
		HeadCommit: &repo_module.PushCommit{Sha1: shaB, Message: "commit B"},
		Len:        1,
	}))
	bandA := insert(marshal(&repo_module.PushCommits{
		Commits: []*repo_module.PushCommit{
			{Sha1: shaB, Message: "commit B"},
			{Sha1: shaA, Message: "commit A"},
		},
		HeadCommit: &repo_module.PushCommit{Sha1: shaB, Message: "commit B"},
		CompareURL: filepath.Join(repo.OwnerName, repo.Name, "compare", shaA+"..."+shaB),
		Len:        2,
	}))
	onlyA := insert(marshal(&repo_module.PushCommits{
		Commits:    []*repo_module.PushCommit{{Sha1: shaA, Message: "commit A"}},
		HeadCommit: &repo_module.PushCommit{Sha1: shaA, Message: "commit A"},
		Len:        1,
	}))

	require.NoError(t, cleanupForcePushedActions(t.Context(), repo, gitRepo, "refs/heads/main", shaB, shaC))

	assert.True(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: onlyB.ID}).IsDeleted)
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: onlyA.ID}).IsDeleted)

	updatedBA := unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: bandA.ID})
	assert.False(t, updatedBA.IsDeleted)
	got := repo_module.NewPushCommits()
	require.NoError(t, json.Unmarshal([]byte(updatedBA.Content), got))
	require.Len(t, got.Commits, 1)
	assert.Equal(t, shaA, got.Commits[0].Sha1)
	assert.Equal(t, 1, got.Len)
}
