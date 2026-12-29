// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package activities_test

import (
	"fmt"
	"path"
	"testing"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	issue_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/json"
	repo_module "gitea.dev/modules/repository"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAction_GetRepoPath(t *testing.T) {
	assert.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: repo.OwnerID})
	action := &activities_model.Action{RepoID: repo.ID}
	assert.Equal(t, path.Join(owner.Name, repo.Name), action.GetRepoPath(t.Context()))
}

func TestAction_GetRepoLink(t *testing.T) {
	assert.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: repo.OwnerID})
	comment := unittest.AssertExistsAndLoadBean(t, &issue_model.Comment{ID: 2})
	action := &activities_model.Action{RepoID: repo.ID, CommentID: comment.ID}
	defer test.MockVariableValue(&setting.AppURL, "https://try.gitea.io/suburl/")()
	defer test.MockVariableValue(&setting.AppSubURL, "/suburl")()
	expected := path.Join(setting.AppSubURL, owner.Name, repo.Name)
	assert.Equal(t, expected, action.GetRepoLink(t.Context()))
	assert.Equal(t, repo.HTMLURL(), action.GetRepoAbsoluteLink(t.Context()))
	assert.Equal(t, comment.HTMLURL(t.Context()), action.GetCommentHTMLURL(t.Context()))
}

func TestActivityReadable(t *testing.T) {
	tt := []struct {
		desc   string
		user   *user_model.User
		doer   *user_model.User
		result bool
	}{{
		desc:   "user should see own activity",
		user:   &user_model.User{ID: 1},
		doer:   &user_model.User{ID: 1},
		result: true,
	}, {
		desc:   "anon should see activity if public",
		user:   &user_model.User{ID: 1},
		result: true,
	}, {
		desc:   "anon should NOT see activity",
		user:   &user_model.User{ID: 1, KeepActivityPrivate: true},
		result: false,
	}, {
		desc:   "user should see own activity if private too",
		user:   &user_model.User{ID: 1, KeepActivityPrivate: true},
		doer:   &user_model.User{ID: 1},
		result: true,
	}, {
		desc:   "other user should NOT see activity",
		user:   &user_model.User{ID: 1, KeepActivityPrivate: true},
		doer:   &user_model.User{ID: 2},
		result: false,
	}, {
		desc:   "admin should see activity",
		user:   &user_model.User{ID: 1, KeepActivityPrivate: true},
		doer:   &user_model.User{ID: 2, IsAdmin: true},
		result: true,
	}}
	for _, test := range tt {
		assert.Equal(t, test.result, activities_model.ActivityReadable(test.user, test.doer), test.desc)
	}
}

func TestConsistencyUpdateAction(t *testing.T) {
	if !setting.Database.Type.IsSQLite3() {
		t.Skip("Test is only for SQLite database.")
	}
	assert.NoError(t, unittest.PrepareTestDatabase())
	id := 8
	unittest.AssertExistsAndLoadBean(t, &activities_model.Action{
		ID: int64(id),
	})
	_, err := db.GetEngine(t.Context()).Exec(`UPDATE action SET created_unix = '' WHERE id = ?`, id)
	assert.NoError(t, err)
	actions := make([]*activities_model.Action, 0, 1)
	//
	// XORM returns an error when created_unix is a string
	//
	err = db.GetEngine(t.Context()).Where("id = ?", id).Find(&actions)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "type string to a int64: invalid syntax")
	}
	//
	// Get rid of incorrectly set created_unix
	//
	for _, wantCount := range []int{1, 0} {
		count, err := activities_model.CountActionCreatedUnixString(t.Context())
		assert.NoError(t, err)
		assert.EqualValues(t, wantCount, count)
		count, err = activities_model.FixActionCreatedUnixString(t.Context())
		assert.NoError(t, err)
		assert.EqualValues(t, wantCount, count)
	}

	//
	// XORM must be happy now
	//
	assert.NoError(t, db.GetEngine(t.Context()).Where("id = ?", id).Find(&actions))
	unittest.CheckConsistencyFor(t, &activities_model.Action{})
}

func TestDeleteIssueActions(t *testing.T) {
	assert.NoError(t, unittest.PrepareTestDatabase())

	// load an issue
	issue := unittest.AssertExistsAndLoadBean(t, &issue_model.Issue{ID: 4})
	assert.NotEqual(t, issue.ID, issue.Index) // it needs to use different ID/Index to test the DeleteIssueActions to delete some actions by IssueIndex

	// insert a comment
	err := db.Insert(t.Context(), &issue_model.Comment{Type: issue_model.CommentTypeComment, IssueID: issue.ID})
	assert.NoError(t, err)
	comment := unittest.AssertExistsAndLoadBean(t, &issue_model.Comment{Type: issue_model.CommentTypeComment, IssueID: issue.ID})

	// truncate action table and insert some actions
	err = db.TruncateBeans(t.Context(), &activities_model.Action{})
	assert.NoError(t, err)
	err = db.Insert(t.Context(), &activities_model.Action{
		OpType:    activities_model.ActionCommentIssue,
		CommentID: comment.ID,
	})
	assert.NoError(t, err)
	err = db.Insert(t.Context(), &activities_model.Action{
		OpType:  activities_model.ActionCreateIssue,
		RepoID:  issue.RepoID,
		Content: fmt.Sprintf("%d|content...", issue.Index),
	})
	assert.NoError(t, err)

	// assert that the actions exist, then delete them
	unittest.AssertCount(t, &activities_model.Action{}, 2)
	assert.NoError(t, activities_model.DeleteIssueActions(t.Context(), issue.RepoID, issue.ID, issue.Index))
	unittest.AssertCount(t, &activities_model.Action{}, 0)
}

func TestPrunePushCommitActions(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	require.NoError(t, db.TruncateBeans(t.Context(), &activities_model.Action{}))

	const (
		repoID      = int64(1)
		otherRepoID = int64(2)
		refMain     = "refs/heads/main"
		shaA        = "1111111111111111111111111111111111111111"
		shaB        = "2222222222222222222222222222222222222222"
		shaC        = "3333333333333333333333333333333333333333"
		shaD        = "4444444444444444444444444444444444444444"
	)

	marshal := func(pc *repo_module.PushCommits) string {
		data, err := json.Marshal(pc)
		require.NoError(t, err)
		return string(data)
	}

	fullOverwrittenContent := marshal(&repo_module.PushCommits{
		Commits:    []*repo_module.PushCommit{{Sha1: shaC, Message: "overwritten C"}},
		HeadCommit: &repo_module.PushCommit{Sha1: shaC, Message: "overwritten C"},
		CompareURL: "owner/repo/compare/" + shaA + "..." + shaC,
		Len:        1,
	})
	partialContent := marshal(&repo_module.PushCommits{
		Commits: []*repo_module.PushCommit{
			{Sha1: shaD, Message: "overwritten D"},
			{Sha1: shaB, Message: "kept B"},
			{Sha1: shaA, Message: "kept A"},
		},
		HeadCommit: &repo_module.PushCommit{Sha1: shaD, Message: "overwritten D"},
		CompareURL: "owner/repo/compare/" + shaA + "..." + shaD,
		Len:        3,
	})
	keptContent := marshal(&repo_module.PushCommits{
		Commits:    []*repo_module.PushCommit{{Sha1: shaA, Message: "kept A"}},
		HeadCommit: &repo_module.PushCommit{Sha1: shaA, Message: "kept A"},
		Len:        1,
	})

	insert := func(userID, targetRepoID int64, refName, content string) *activities_model.Action {
		act := &activities_model.Action{
			UserID:    userID,
			ActUserID: 2,
			RepoID:    targetRepoID,
			OpType:    activities_model.ActionCommitRepo,
			RefName:   refName,
			Content:   content,
		}
		require.NoError(t, db.Insert(t.Context(), act))
		return act
	}

	// Watcher duplicates of a fully overwritten push.
	fullOwner := insert(2, repoID, refMain, fullOverwrittenContent)
	fullWatcher := insert(4, repoID, refMain, fullOverwrittenContent)
	// Legacy short branch name containing an overwritten commit.
	legacyShort := insert(2, repoID, "main", fullOverwrittenContent)
	// Partial push where only the head commit is overwritten.
	partial := insert(2, repoID, refMain, partialContent)
	// Actions that must stay untouched.
	kept := insert(2, repoID, refMain, keptContent)
	createBranch := insert(2, repoID, refMain, "")
	otherBranch := insert(2, repoID, "refs/heads/other", fullOverwrittenContent)
	otherRepo := insert(2, otherRepoID, refMain, fullOverwrittenContent)

	isOverwritten := func(sha string) bool {
		return sha == shaC || sha == shaD
	}

	// Dry run reports exact count without mutating DB.
	affected, err := activities_model.PrunePushCommitActions(t.Context(), repoID, refMain, isOverwritten, true)
	require.NoError(t, err)
	assert.EqualValues(t, 4, affected)
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: fullOwner.ID}).IsDeleted)
	assert.Equal(t, partialContent, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: partial.ID}).Content)

	// Apply changes.
	affected, err = activities_model.PrunePushCommitActions(t.Context(), repoID, refMain, isOverwritten, false)
	require.NoError(t, err)
	assert.EqualValues(t, 4, affected)

	assert.True(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: fullOwner.ID}).IsDeleted)
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: fullWatcher.ID}).IsDeleted)
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: legacyShort.ID}).IsDeleted)

	updatedPartial := unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: partial.ID})
	assert.False(t, updatedPartial.IsDeleted)
	gotPartial := repo_module.NewPushCommits()
	require.NoError(t, json.Unmarshal([]byte(updatedPartial.Content), gotPartial))
	require.Len(t, gotPartial.Commits, 2)
	assert.Equal(t, shaB, gotPartial.Commits[0].Sha1)
	assert.Equal(t, shaA, gotPartial.Commits[1].Sha1)
	assert.Equal(t, 2, gotPartial.Len)
	require.NotNil(t, gotPartial.HeadCommit)
	assert.Equal(t, shaB, gotPartial.HeadCommit.Sha1)
	assert.Equal(t, "owner/repo/compare/"+shaA+"..."+shaB, gotPartial.CompareURL)

	assert.False(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: kept.ID}).IsDeleted)
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: createBranch.ID}).IsDeleted)
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: otherBranch.ID}).IsDeleted)
	assert.False(t, unittest.AssertExistsAndLoadBean(t, &activities_model.Action{ID: otherRepo.ID}).IsDeleted)

	// Soft-deleted entries are hidden from feeds but retained when IncludeDeleted is true (heatmap).
	user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	visible, _, err := activities_model.GetFeeds(t.Context(), activities_model.GetFeedsOptions{
		RequestedUser:  user2,
		Actor:          user2,
		IncludePrivate: true,
	})
	require.NoError(t, err)
	for _, act := range visible {
		assert.NotEqual(t, fullOwner.ID, act.ID)
		assert.NotEqual(t, legacyShort.ID, act.ID)
	}
	withDeleted, _, err := activities_model.GetFeeds(t.Context(), activities_model.GetFeedsOptions{
		RequestedUser:  user2,
		Actor:          user2,
		IncludePrivate: true,
		IncludeDeleted: true,
	})
	require.NoError(t, err)
	var sawDeleted bool
	for _, act := range withDeleted {
		if act.ID == fullOwner.ID {
			sawDeleted = true
		}
	}
	assert.True(t, sawDeleted)
}
