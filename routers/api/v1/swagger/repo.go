// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package swagger

import (
	api "forgejo.org/modules/structs"
)

// Repository
// swagger:response Repository
type swaggerResponseRepository struct {
	// in:body
	Body api.Repository `json:"body"`
}

// RepoStorageMove
// swagger:response RepoStorageMove
type swaggerResponseRepoStorageMove struct {
	// in:body
	Body api.RepoStorageMove `json:"body"`
}

// RepoStorageMoveList
// swagger:response RepoStorageMoveList
type swaggerResponseRepoStorageMoveList struct {
	// in:body
	Body []api.RepoStorageMove `json:"body"`
}

// RepositoryList
// swagger:response RepositoryList
type swaggerResponseRepositoryList struct {
	// in:body
	Body []api.Repository `json:"body"`

	// The total number of repositories
	TotalCount int64 `json:"X-Total-Count"`
}

// RepositoryListWithoutPagination - Repositories without pagination headers
// swagger:response RepositoryListWithoutPagination
type swaggerRepositoryListWithoutPagination struct {
	// in:body
	Body []api.Repository `json:"body"`
}

// Branch
// swagger:response Branch
type swaggerResponseBranch struct {
	// in:body
	Body api.Branch `json:"body"`
}

// DeleteBranchesResult
// swagger:response DeleteBranchesResult
type swaggerResponseDeleteBranchesResult struct {
	// in:body
	Body api.DeleteBranchesResult `json:"body"`
}

// BranchList
// swagger:response BranchList
type swaggerResponseBranchList struct {
	// in:body
	Body []api.Branch `json:"body"`

	// The total number of branches
	TotalCount int64 `json:"X-Total-Count"`
}

// BranchProtection
// swagger:response BranchProtection
type swaggerResponseBranchProtection struct {
	// in:body
	Body api.BranchProtection `json:"body"`
}

// BranchProtectionList
// swagger:response BranchProtectionList
type swaggerResponseBranchProtectionList struct {
	// in:body
	Body []api.BranchProtection `json:"body"`
}

// TagList
// swagger:response TagList
type swaggerResponseTagList struct {
	// in:body
	Body []api.Tag `json:"body"`

	// The total number of tags
	TotalCount int64 `json:"X-Total-Count"`
}

// Tag
// swagger:response Tag
type swaggerResponseTag struct {
	// in:body
	Body api.Tag `json:"body"`
}

// AnnotatedTag
// swagger:response AnnotatedTag
type swaggerResponseAnnotatedTag struct {
	// in:body
	Body api.AnnotatedTag `json:"body"`
}

// TagProtectionList
// swagger:response TagProtectionList
type swaggerResponseTagProtectionList struct {
	// in:body
	Body []api.TagProtection `json:"body"`
}

// ReviewLabelList
// swagger:response ReviewLabelList
type swaggerResponseReviewLabelList struct {
	// in:body
	Body []api.ReviewLabel `json:"body"`
}

// ReviewLabel
// swagger:response ReviewLabel
type swaggerResponseReviewLabel struct {
	// in:body
	Body api.ReviewLabel `json:"body"`
}

// TagProtection
// swagger:response TagProtection
type swaggerResponseTagProtection struct {
	// in:body
	Body api.TagProtection `json:"body"`
}

// Reference
// swagger:response Reference
type swaggerResponseReference struct {
	// in:body
	Body api.Reference `json:"body"`
}

// ReferenceList
// swagger:response ReferenceList
type swaggerResponseReferenceList struct {
	// in:body
	Body []api.Reference `json:"body"`
}

// Hook
// swagger:response Hook
type swaggerResponseHook struct {
	// in:body
	Body api.Hook `json:"body"`
}

// HookList
// swagger:response HookList
type swaggerResponseHookList struct {
	// in:body
	Body []api.Hook `json:"body"`

	// The total number of hooks
	TotalCount int64 `json:"X-Total-Count"`
}

// HookListWithoutPagination - Hooks without pagination headers
// swagger:response HookListWithoutPagination
type swaggerHookListWithoutPagination struct {
	// in:body
	Body []api.Hook `json:"body"`
}

// GitHook
// swagger:response GitHook
type swaggerResponseGitHook struct {
	// in:body
	Body api.GitHook `json:"body"`
}

// GitHookList
// swagger:response GitHookList
type swaggerResponseGitHookList struct {
	// in:body
	Body []api.GitHook `json:"body"`
}

// Release
// swagger:response Release
type swaggerResponseRelease struct {
	// in:body
	Body api.Release `json:"body"`
}

// GeneratedReleaseNotes
// swagger:response GeneratedReleaseNotes
type swaggerResponseGeneratedReleaseNotes struct {
	// in:body
	Body api.GeneratedReleaseNotes `json:"body"`
}

// ReleaseList
// swagger:response ReleaseList
type swaggerResponseReleaseList struct {
	// in:body
	Body []api.Release `json:"body"`

	// The total number of releases
	TotalCount int64 `json:"X-Total-Count"`
}

// MergeQueueEntry
// swagger:response MergeQueueEntry
type swaggerResponseMergeQueueEntry struct {
	// in:body
	Body api.MergeQueueEntry `json:"body"`
}

// MergeQueueEntryList
// swagger:response MergeQueueEntryList
type swaggerResponseMergeQueueEntryList struct {
	// in:body
	Body []api.MergeQueueEntry `json:"body"`
}

// PullRequest
// swagger:response PullRequest
type swaggerResponsePullRequest struct {
	// in:body
	Body api.PullRequest `json:"body"`
}

// PullRequestList
// swagger:response PullRequestList
type swaggerResponsePullRequestList struct {
	// in:body
	Body []api.PullRequest `json:"body"`
}

// PullReview
// swagger:response PullReview
type swaggerResponsePullReview struct {
	// in:body
	Body api.PullReview `json:"body"`
}

// PullTask
// swagger:response PullTask
type swaggerResponsePullTask struct {
	// in:body
	Body api.PullTask `json:"body"`
}

// PullTaskList
// swagger:response PullTaskList
type swaggerResponsePullTaskList struct {
	// in:body
	Body []api.PullTask `json:"body"`
}

// PullReviewList
// swagger:response PullReviewList
type swaggerResponsePullReviewList struct {
	// in:body
	Body []api.PullReview `json:"body"`

	// The total number of pull reviews
	TotalCount int64 `json:"X-Total-Count"`
}

// PullApprovalRuleList
// swagger:response PullApprovalRuleList
type swaggerResponsePullApprovalRuleList struct {
	// in:body
	Body []api.PullApprovalRule `json:"body"`
}

// RulesFileValidation
// swagger:response RulesFileValidation
type swaggerResponseRulesFileValidation struct {
	// in:body
	Body api.RulesFileValidation `json:"body"`
}

// PullMergeCheck
// swagger:response PullMergeCheck
type swaggerResponsePullMergeCheck struct {
	// in:body
	Body api.PullMergeCheck `json:"body"`
}

// PullRequestStack
// swagger:response PullRequestStack
type swaggerResponsePullRequestStack struct {
	// in:body
	Body api.PullRequestStack `json:"body"`
}

// PullReviewListWithoutPagination - Review requests without pagination headers
// swagger:response PullReviewListWithoutPagination
type swaggerPullReviewListWithoutPagination struct {
	// in:body
	Body []api.PullReview `json:"body"`
}

// PullComment
// swagger:response PullReviewComment
type swaggerPullReviewComment struct {
	// in:body
	Body api.PullReviewComment `json:"body"`
}

// PullCommentList
// swagger:response PullReviewCommentList
type swaggerResponsePullReviewCommentList struct {
	// in:body
	Body []api.PullReviewComment `json:"body"`
}

// CommitStatus
// swagger:response CommitStatus
type swaggerResponseStatus struct {
	// in:body
	Body api.CommitStatus `json:"body"`
}

// CommitStatusList
// swagger:response CommitStatusList
type swaggerResponseCommitStatusList struct {
	// in:body
	Body []api.CommitStatus `json:"body"`

	// The total number of commit statuses
	TotalCount int64 `json:"X-Total-Count"`
}

// CommitStatusListWithoutPagination - Commit statuses without pagination headers
// swagger:response CommitStatusListWithoutPagination
type swaggerCommitStatusListWithoutPagination struct {
	// in:body
	Body []api.CommitStatus `json:"body"`
}

// WatchInfo
// swagger:response WatchInfo
type swaggerResponseWatchInfo struct {
	// in:body
	Body api.WatchInfo `json:"body"`
}

// SearchResults
// swagger:response SearchResults
type swaggerResponseSearchResults struct {
	// in:body
	Body api.SearchResults `json:"body"`
}

// AttachmentList
// swagger:response AttachmentList
type swaggerResponseAttachmentList struct {
	// in: body
	Body []api.Attachment `json:"body"`
}

// Attachment
// swagger:response Attachment
type swaggerResponseAttachment struct {
	// in: body
	Body api.Attachment `json:"body"`
}

// GitTreeResponse
// swagger:response GitTreeResponse
type swaggerGitTreeResponse struct {
	// in: body
	Body api.GitTreeResponse `json:"body"`
}

// GitBlob
// swagger:response GitBlob
type swaggerGitBlob struct {
	// in: body
	Body api.GitBlob `json:"body"`
}

// GitBlobList
// swagger:response GitBlobList
type swaggerGitBlobList struct {
	// in: body
	Body []api.GitBlob `json:"body"`
}

// Commit
// swagger:response Commit
type swaggerCommit struct {
	// in: body
	Body api.Commit `json:"body"`
}

// CommitList
// swagger:response CommitList
type swaggerCommitList struct {
	// in: body
	Body []api.Commit `json:"body"`
}

// ChangedFileList
// swagger:response ChangedFileList
type swaggerChangedFileList struct {
	// in: body
	Body []api.ChangedFile `json:"body"`

	// The total number of changed files
	TotalCount int64 `json:"X-Total-Count"`
}

// ChangedFileListWithPagination
// swagger:response ChangedFileListWithPagination
type swaggerChangedFileListWithPagination struct {
	// The current page
	Page int `json:"X-Page"`

	// Commits per page
	PerPage int `json:"X-PerPage"`

	// Total number of pages
	PageCount int `json:"X-PageCount"`

	// True if there is another page
	HasMore bool `json:"X-HasMore"`

	// in: body
	Body []api.ChangedFile `json:"body"`
}

// Note
// swagger:response Note
type swaggerNote struct {
	// in: body
	Body api.Note `json:"body"`
}

// EmptyRepository
// swagger:response EmptyRepository
type swaggerEmptyRepository struct {
	// in: body
	Body api.APIError `json:"body"`
}

// FileResponse
// swagger:response FileResponse
type swaggerFileResponse struct {
	// in: body
	Body api.FileResponse `json:"body"`
}

// FilesResponse
// swagger:response FilesResponse
type swaggerFilesResponse struct {
	// in: body
	Body api.FilesResponse `json:"body"`
}

// ContentsResponse
// swagger:response ContentsResponse
type swaggerContentsResponse struct {
	// in: body
	Body api.ContentsResponse `json:"body"`
}

// ContentsListResponse
// swagger:response ContentsListResponse
type swaggerContentsListResponse struct {
	// in:body
	Body []api.ContentsResponse `json:"body"`
}

// FileDeleteResponse
// swagger:response FileDeleteResponse
type swaggerFileDeleteResponse struct {
	// in: body
	Body api.FileDeleteResponse `json:"body"`
}

// TopicListResponse
// swagger:response TopicListResponse
type swaggerTopicListResponse struct {
	// in: body
	Body []api.TopicResponse `json:"body"`
}

// TopicNames
// swagger:response TopicNames
type swaggerTopicNames struct {
	// in: body
	Body api.TopicName `json:"body"`
}

// CodeSearchResults
// swagger:response CodeSearchResults
type swaggerCodeSearchResults struct {
	// in: body
	Body []api.CodeSearchResult `json:"body"`
}

// LanguageStatistics
// swagger:response LanguageStatistics
type swaggerLanguageStatistics struct {
	// in: body
	Body map[string]int64 `json:"body"`
}

// CombinedStatus
// swagger:response CombinedStatus
type swaggerCombinedStatus struct {
	// in: body
	Body api.CombinedStatus `json:"body"`
}

// WikiPageList
// swagger:response WikiPageList
type swaggerWikiPageList struct {
	// in:body
	Body []api.WikiPageMetaData `json:"body"`

	// The total number of wiki pages
	TotalCount int64 `json:"X-Total-Count"`
}

// WikiPage
// swagger:response WikiPage
type swaggerWikiPage struct {
	// in:body
	Body api.WikiPage `json:"body"`
}

// WikiCommitList
// swagger:response WikiCommitList
type swaggerWikiCommitList struct {
	// in:body
	Body api.WikiCommitList `json:"body"`

	// The total number of wiki commits
	TotalCount int64 `json:"X-Total-Count"`
}

// PushMirror
// swagger:response PushMirror
type swaggerPushMirror struct {
	// in:body
	Body api.PushMirror `json:"body"`
}

// PushMirrorList
// swagger:response PushMirrorList
type swaggerPushMirrorList struct {
	// in:body
	Body []api.PushMirror `json:"body"`

	// The total number of push mirrors
	TotalCount int64 `json:"X-Total-Count"`
}

// RepoCollaboratorPermission
// swagger:response RepoCollaboratorPermission
type swaggerRepoCollaboratorPermission struct {
	// in:body
	Body api.RepoCollaboratorPermission `json:"body"`
}

// RepoIssueConfig
// swagger:response RepoIssueConfig
type swaggerRepoIssueConfig struct {
	// in:body
	Body api.IssueConfig `json:"body"`
}

// RepoIssueConfigValidation
// swagger:response RepoIssueConfigValidation
type swaggerRepoIssueConfigValidation struct {
	// in:body
	Body api.IssueConfigValidation `json:"body"`
}

// RepoNewIssuePinsAllowed
// swagger:response RepoNewIssuePinsAllowed
type swaggerRepoNewIssuePinsAllowed struct {
	// in:body
	Body api.NewIssuePinsAllowed `json:"body"`
}

// BlockedUserList
// swagger:response BlockedUserList
type swaggerBlockedUserList struct {
	// in:body
	Body []api.BlockedUser `json:"body"`
}

// TasksList
// swagger:response TasksList
type swaggerRepoTasksList struct {
	// in:body
	Body api.ActionTaskResponse `json:"body"`
}

// swagger:response Compare
type swaggerCompare struct {
	// in:body
	Body api.Compare `json:"body"`
}

// SyncForkInfo
// swagger:response SyncForkInfo
type swaggerSyncForkInfo struct {
	// in:body
	Body api.SyncForkInfo `json:"body"`
}

// ActionEnvironmentAddition
// swagger:response ActionEnvironmentAddition
type swaggerActionEnvironmentAddition struct {
	// in:body
	Body api.ActionEnvironmentAddition `json:"body"`
}

// ActionEnvironment
// swagger:response ActionEnvironment
type swaggerActionEnvironment struct {
	// in:body
	Body api.ActionEnvironment `json:"body"`
}

// ActionEnvironmentList
// swagger:response ActionEnvironmentList
type swaggerActionEnvironmentList struct {
	// in:body
	Body []api.ActionEnvironment `json:"body"`
}

// ActionDeploymentList
// swagger:response ActionDeploymentList
type swaggerActionDeploymentList struct {
	// in:body
	Body []api.ActionDeployment `json:"body"`
}

// ActionRunList
// swagger:response ActionRunList
type swaggerActionRunList struct {
	// in:body
	Body api.ListActionRunResponse `json:"body"`
}

// ActionRunSummaryList
// swagger:response ActionRunSummaryList
type swaggerActionRunSummaryList struct {
	// in:body
	Body api.ListActionRunSummaryResponse `json:"body"`
}

// DeleteActionRunsResult
// swagger:response DeleteActionRunsResult
type swaggerDeleteActionRunsResult struct {
	// in:body
	Body api.DeleteActionRunsResult `json:"body"`
}

// ActionTestReport
// swagger:response ActionTestReport
type swaggerActionTestReport struct {
	// in:body
	Body api.ActionTestReport `json:"body"`
}

// ActionRun
// swagger:response ActionRun
type swaggerActionRun struct {
	// in:body
	Body api.ActionRun `json:"body"`
}

// ActionRunJobList
// swagger:response ActionRunJobList
type swaggerActionRunJobList struct {
	// in:body
	Body []api.ActionRunJob `json:"body"`
}

// ActionArtifactList
// swagger:response ActionArtifactList
type swaggerActionArtifactList struct {
	// in:body
	Body []api.ActionArtifact `json:"body"`
}

// ActionArtifact
// swagger:response ActionArtifact
type swaggerActionArtifact struct {
	// in:body
	Body api.ActionArtifact `json:"body"`
}

// RepoBranchWorkflow
// swagger:response RepoBranchWorkflow
type swaggerResponseRepoBranchWorkflow struct {
	// in:body
	Body api.RepoBranchWorkflow `json:"body"`
}

// RepoBranchingModel
// swagger:response RepoBranchingModel
type swaggerResponseRepoBranchingModel struct {
	// in:body
	Body api.RepoBranchingModel `json:"body"`
}

// AccessRowList
// swagger:response AccessRowList
type swaggerResponseAccessRowList struct {
	// in:body
	Body []api.AccessRow `json:"body"`
}

// DependencyList
// swagger:response DependencyList
type swaggerResponseDependencyList struct {
	// in:body
	Body api.DependencyList `json:"body"`

	// The total number of dependencies that match
	TotalCount int64 `json:"X-Total-Count"`
}

// SBOM is an SPDX 2.3 or CycloneDX 1.6 JSON document
// swagger:response SBOM
type swaggerResponseSBOM struct {
	// in:body
	Body any `json:"body"`
}

// VulnerabilityAlertList
// swagger:response VulnerabilityAlertList
type swaggerResponseVulnerabilityAlertList struct {
	// in:body
	Body []api.VulnerabilityAlert `json:"body"`

	// The total number of alerts that match
	TotalCount int64 `json:"X-Total-Count"`
}

// VulnerabilityAlert
// swagger:response VulnerabilityAlert
type swaggerResponseVulnerabilityAlert struct {
	// in:body
	Body api.VulnerabilityAlert `json:"body"`
}

// SecretScanningLocationList
// swagger:response SecretScanningLocationList
type swaggerResponseSecretScanningLocationList struct {
	// in:body
	Body []api.SecretScanningLocation `json:"body"`
}

// SecretScanningStatus
// swagger:response SecretScanningStatus
type swaggerResponseSecretScanningStatus struct {
	// in:body
	Body api.SecretScanningStatus `json:"body"`
}

// SecretScanningAlertList
// swagger:response SecretScanningAlertList
type swaggerResponseSecretScanningAlertList struct {
	// in:body
	Body []api.SecretScanningAlert `json:"body"`

	// The total number of alerts that match
	TotalCount int64 `json:"X-Total-Count"`
}

// SecretScanningAlert
// swagger:response SecretScanningAlert
type swaggerResponseSecretScanningAlert struct {
	// in:body
	Body api.SecretScanningAlert `json:"body"`
}

// DependencyUsageList
// swagger:response DependencyUsageList
type swaggerResponseDependencyUsageList struct {
	// in:body
	Body []api.DependencyUsage `json:"body"`

	// The total number of dependencies that match
	TotalCount int64 `json:"X-Total-Count"`
}

// RepoVulnerabilityAlertList
// swagger:response RepoVulnerabilityAlertList
type swaggerResponseRepoVulnerabilityAlertList struct {
	// in:body
	Body []api.RepoVulnerabilityAlert `json:"body"`

	// The total number of alerts that match
	TotalCount int64 `json:"X-Total-Count"`
}
