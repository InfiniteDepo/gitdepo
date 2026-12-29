// Copyright 2024 The Forgejo Authors. All rights reserved.
// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package swagger

import (
	ffed "forgejo.org/modules/forgefed"
	api "forgejo.org/modules/structs"
	"forgejo.org/services/forms"
)

// not actually a response, just a hack to get go-swagger to include definitions
// of the various XYZOption structs

// parameterBodies
// swagger:response parameterBodies
type swaggerParameterBodies struct {
	// in:body
	ForgeLike ffed.ForgeLike

	// in:body
	APRemoteFollowOption api.APRemoteFollowOption `json:"body"`

	// in:body
	AddCollaboratorOption api.AddCollaboratorOption

	// in:body
	ReplaceFlagsOption api.ReplaceFlagsOption

	// in:body
	CreateEmailOption api.CreateEmailOption
	// in:body
	DeleteEmailOption api.DeleteEmailOption

	// in:body
	CreateHookOption api.CreateHookOption
	// in:body
	EditHookOption api.EditHookOption

	// in:body
	EditGitHookOption api.EditGitHookOption

	// in:body
	CreateIssueOption api.CreateIssueOption
	// in:body
	EditIssueOption api.EditIssueOption
	// in:body
	EditDeadlineOption api.EditDeadlineOption

	// in:body
	CreateIssueCommentOption api.CreateIssueCommentOption
	// in:body
	EditIssueCommentOption api.EditIssueCommentOption
	// in:body
	IssueMeta api.IssueMeta

	// in:body
	IssueLabelsOption api.IssueLabelsOption

	// in:body
	DeleteLabelsOption api.DeleteLabelsOption

	// in:body
	CreateKeyOption api.CreateKeyOption

	// in:body
	CreateOrgDeployKeyOption api.CreateOrgDeployKeyOption

	// in:body
	EditOrgDeployKeyOption api.EditOrgDeployKeyOption

	// in:body
	CreateProjectOption api.CreateProjectOption

	// in:body
	EditProjectOption api.EditProjectOption

	// in:body
	TransferProjectOption api.TransferProjectOption

	// in:body
	RenameUserOption api.RenameUserOption

	// in:body
	CreateIssueTypeOption api.CreateIssueTypeOption
	// in:body
	EditIssueTypeOption api.EditIssueTypeOption
	// in:body
	CreateIssueFieldOption api.CreateIssueFieldOption
	// in:body
	EditIssueFieldOption api.EditIssueFieldOption

	// in:body
	CreateLabelOption api.CreateLabelOption
	// in:body
	EditLabelOption api.EditLabelOption

	// in:body
	MarkupOption api.MarkupOption
	// in:body
	MarkdownOption api.MarkdownOption

	// in:body
	RulesFileValidateOption api.RulesFileValidateOption

	// in:body
	CreateMilestoneOption api.CreateMilestoneOption
	// in:body
	EditMilestoneOption api.EditMilestoneOption

	// in:body
	CreateOrgOption api.CreateOrgOption
	// in:body
	EditOrgOption api.EditOrgOption
	// in:body
	ArchiveOrgOption api.ArchiveOrgOption
	// in:body
	RestoreTrashOption api.RestoreTrashOption

	// in:body
	RestoreRepoBundleOption api.RestoreRepoBundleOption
	// in:body
	RestoreProjectRepoBundlesOption api.RestoreProjectRepoBundlesOption

	// in:body
	CreateBackupPolicyOption api.CreateBackupPolicyOption
	// in:body
	EditBackupPolicyOption api.EditBackupPolicyOption

	// in:body
	RestoreProjectSnapshotOption api.RestoreProjectSnapshotOption

	// in:body
	EditRepoBranchWorkflowOption api.EditRepoBranchWorkflowOption

	// in:body
	EditRepoBranchingModelOption api.EditRepoBranchingModelOption

	// in:body
	CreatePullRequestOption api.CreatePullRequestOption
	// in:body
	EditPullRequestOption api.EditPullRequestOption
	// in:body
	MergePullRequestOption forms.MergePullRequestForm
	// in:body
	AddStackToMergeQueueOption api.AddStackToMergeQueueOption

	// in:body
	CreateReleaseOption api.CreateReleaseOption
	// in:body
	EditReleaseOption api.EditReleaseOption
	// in:body
	GenerateReleaseNotesOption api.GenerateReleaseNotesOption
	// in:body
	EditVulnerabilityAlertOption api.EditVulnerabilityAlertOption

	// in:body
	EditSecretScanningAlertOption api.EditSecretScanningAlertOption
	// in:body
	RedactSecretScanningTextOption api.RedactSecretScanningTextOption

	// in:body
	CreateRepoOption api.CreateRepoOption
	// in:body
	EditRepoOption api.EditRepoOption
	// in:body
	UpdateBranchRepoOption api.UpdateBranchRepoOption
	// in:body
	TransferRepoOption api.TransferRepoOption
	// in:body
	CreateRepoStorageMoveOption api.CreateRepoStorageMoveOption
	// in:body
	CreateForkOption api.CreateForkOption
	// in:body
	GenerateRepoOption api.GenerateRepoOption

	// in:body
	CreateStatusOption api.CreateStatusOption

	// in:body
	CreateTeamOption api.CreateTeamOption
	// in:body
	EditTeamOption api.EditTeamOption
	// in:body
	AcceptTeamInviteOptions api.AcceptTeamInviteOptions

	// in:body
	AddTimeOption api.AddTimeOption

	// in:body
	CreateUserOption api.CreateUserOption

	// in:body
	EditUserOption api.EditUserOption

	// in:body
	EditAttachmentOptions api.EditAttachmentOptions

	// in:body
	ChangeFilesOptions api.ChangeFilesOptions

	// in:body
	CreateFileOptions api.CreateFileOptions

	// in:body
	UpdateFileOptions api.UpdateFileOptions

	// in:body
	DeleteFileOptions api.DeleteFileOptions

	// in:body
	CommitDateOptions api.CommitDateOptions

	// in:body
	RepoTopicOptions api.RepoTopicOptions

	// in:body
	EditReactionOption api.EditReactionOption

	// in:body
	CreateBranchRepoOption api.CreateBranchRepoOption

	// in:body
	UpdateGitRefOption api.UpdateGitRefOption

	// in:body
	DeleteBranchesOption api.DeleteBranchesOption

	// in:body
	CreateBranchProtectionOption api.CreateBranchProtectionOption

	// in:body
	EditBranchProtectionOption api.EditBranchProtectionOption

	// in:body
	CreateOrgBranchProtectionOption api.CreateOrgBranchProtectionOption

	// in:body
	EditOrgBranchProtectionOption api.EditOrgBranchProtectionOption

	// in:body
	CreateOAuth2ApplicationOptions api.CreateOAuth2ApplicationOptions

	// in:body
	CreatePullReviewOptions api.CreatePullReviewOptions

	// in:body
	CreatePullReviewComment api.CreatePullReviewComment

	// in:body
	CreatePullReviewCommentOptions api.CreatePullReviewCommentOptions

	// in:body
	SubmitPullReviewOptions api.SubmitPullReviewOptions

	// in:body
	CreatePullTaskOption api.CreatePullTaskOption

	// in:body
	EditPullTaskOption api.EditPullTaskOption

	// in:body
	DismissPullReviewOptions api.DismissPullReviewOptions

	// in:body
	MigrateRepoOptions api.MigrateRepoOptions

	// in:body
	PullReviewRequestOptions api.PullReviewRequestOptions

	// in:body
	CreateTagOption api.CreateTagOption

	// in:body
	CreateTagProtectionOption api.CreateTagProtectionOption

	// in:body
	EditTagProtectionOption api.EditTagProtectionOption

	// in:body
	ReviewLabelOption api.ReviewLabelOption

	// in:body
	CreateAccessTokenOption api.CreateAccessTokenOption

	// in:body
	CreateOwnedAccessTokenOption api.CreateOwnedAccessTokenOption

	// in:body
	RotateOwnedAccessTokenOption api.RotateOwnedAccessTokenOption

	// in:body
	EditOwnedAccessTokenOption api.EditOwnedAccessTokenOption

	// in:body
	UserSettingsOptions api.UserSettingsOptions

	// in:body
	CreateWikiPageOptions api.CreateWikiPageOptions

	// in:body
	CreatePushMirrorOption api.CreatePushMirrorOption

	// in:body
	UpdateUserAvatarOptions api.UpdateUserAvatarOption

	// in:body
	UpdateRepoAvatarOptions api.UpdateRepoAvatarOption

	// in:body
	CreateOrUpdateSecretOption api.CreateOrUpdateSecretOption

	// in:body
	SecretReferenceTickOption api.SecretReferenceTickOption

	// in:body
	CreateVariableOption api.CreateVariableOption

	// in:body
	RenameOrgOption api.RenameOrgOption

	// in:body
	UpdateVariableOption api.UpdateVariableOption

	// in:body
	DispatchWorkflowOption api.DispatchWorkflowOption

	// in:body
	ReviewDeploymentsOption api.ReviewDeploymentsOption

	// in:body
	CreateOrUpdateEnvironmentOption api.CreateOrUpdateEnvironmentOption
	// in:body
	EnvironmentAdditionOption api.EnvironmentAdditionOption

	// in:body
	CreateQuotaGroupOptions api.CreateQuotaGroupOptions

	// in:body
	SecretPurgeOption api.SecretPurgeOption

	// in:body
	CreateUserGroupOption api.CreateUserGroupOption

	// in:body
	EditUserGroupOption api.EditUserGroupOption

	// in:body
	SetOrgAdminExclusionsOption api.SetOrgAdminExclusionsOption

	// in:body
	CreateAnnouncementOption api.CreateAnnouncementOption

	// in:body
	EditAnnouncementOption api.EditAnnouncementOption

	// in:body
	EditMaintenanceOption api.EditMaintenanceOption

	// in:body
	EditIPAllowlistOption api.EditIPAllowlistOption

	// in:body
	CreateLogShippingDestinationOption api.CreateLogShippingDestinationOption

	// in:body
	EditLogShippingDestinationOption api.EditLogShippingDestinationOption

	// in:body
	CreateBackupNotificationChannelOption api.CreateBackupNotificationChannelOption

	// in:body
	EditBackupNotificationChannelOption api.EditBackupNotificationChannelOption

	// in:body
	CreateQuotaRuleOptions api.CreateQuotaRuleOptions

	// in:body
	EditQuotaRuleOptions api.EditQuotaRuleOptions

	// in:body
	SetUserQuotaGroupsOptions api.SetUserQuotaGroupsOptions

	// in:body
	NoteOptions api.NoteOptions

	// in:body
	IssueLockOption api.IssueLockOption

	// in:body
	RegisterRunnerOptions api.RegisterRunnerOptions
}
