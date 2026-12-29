// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package doctor

import (
	"testing"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/git"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPruneForcePushedActions(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	require.NoError(t, db.TruncateBeans(t.Context(), &activities_model.Action{}))

	tmpRoot := t.TempDir()
	defer test.MockVariableValue(&setting.RepoRootPath, tmpRoot)()

	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	repo.OwnerName = "user2"
	repo.Name = "doctor-prune-test"
	repo.ObjectFormatName = "sha1"
	repo.IsEmpty = false
	_, err := db.GetEngine(t.Context()).ID(repo.ID).Cols("name", "object_format_name", "is_empty").Update(repo)
	require.NoError(t, err)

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
	_ = commitFile("commit C", "c", shaA)
	const missingSHA = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"

	marshal := func(sha string) string {
		data, err := json.Marshal(&repo_module.PushCommits{
			Commits:    []*repo_module.PushCommit{{Sha1: sha, Message: sha}},
			HeadCommit: &repo_module.PushCommit{Sha1: sha, Message: sha},
			Len:        1,
		})
		require.NoError(t, err)
		return string(data)
	}
	insert := func(refName, content string) *activities_model.Action {
		act := &activities_model.Action{
			UserID:    2,
			ActUserID: 2,
			RepoID:    repo.ID,
			OpType:    activities_model.ActionCommitRepo,
			RefName:   refName,
			Content:   content,
		}
		require.NoError(t, db.Insert(t.Context(), act))
		return act
	}

	reachable := insert("refs/heads/main", marshal(shaA))
	overwritten := insert("refs/heads/main", marshal(shaB))
	legacyGCd := insert("main", marshal(missingSHA))
	deletedBranch := insert("refs/heads/deleted-branch", marshal(shaB))

	logger := log.GetManager().GetLogger(log.DEFAULT)

	// Dry-run does not modify database.
	require.NoError(t, pruneForcePushedActions(t.Context(), logger, false))
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: overwritten.ID}).IsDeleted)
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: legacyGCd.ID}).IsDeleted)

	// Fix soft-deletes unreachable/GC'd entries on existing branches and keeps reachable and deleted-branch entries.
	require.NoError(t, pruneForcePushedActions(t.Context(), logger, true))
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: reachable.ID}).IsDeleted)
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: overwritten.ID}).IsDeleted)
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: legacyGCd.ID}).IsDeleted)
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: deletedBranch.ID}).IsDeleted)
}
