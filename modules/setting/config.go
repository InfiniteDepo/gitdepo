// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"strings"
	"sync"

	"forgejo.org/modules/log"
	"forgejo.org/modules/setting/config"
)

type PictureStruct struct {
	DisableGravatar       *config.Value[bool]
	EnableFederatedAvatar *config.Value[bool]
}

type OpenWithEditorApp struct {
	DisplayName string
	OpenURL     string
}

type OpenWithEditorAppsType []OpenWithEditorApp

func (t OpenWithEditorAppsType) ToTextareaString() string {
	var ret strings.Builder
	for _, app := range t {
		ret.WriteString(app.DisplayName + " = " + app.OpenURL + "\n")
	}
	return ret.String()
}

func DefaultOpenWithEditorApps() OpenWithEditorAppsType {
	return OpenWithEditorAppsType{
		{
			DisplayName: "VS Code",
			OpenURL:     "vscode://vscode.git/clone?url={url}",
		},
		{
			DisplayName: "VSCodium",
			OpenURL:     "vscodium://vscode.git/clone?url={url}",
		},
		{
			DisplayName: "Intellij IDEA",
			OpenURL:     "jetbrains://idea/checkout/git?idea.required.plugins.id=Git4Idea&checkout.repo={url}",
		},
	}
}

type RepositoryStruct struct {
	OpenWithEditorApps *config.Value[OpenWithEditorAppsType]
}

type ConfigStruct struct {
	Picture         *PictureStruct
	Repository      *RepositoryStruct
	Maintenance     *config.Value[MaintenanceState]
	IPAllowlist     *config.Value[IPAllowlistState]
	OAuth2AppPolicy *config.Value[OAuth2AppPolicyState]
	WebhookTypes    *config.Value[WebhookTypesState]
	RepoUnitPolicy  *config.Value[RepoUnitPolicyState]
	PersonalRepos   *config.Value[PersonalReposState]
	// DefaultBranchProtection protects the default branch of new repositories (organizations can override it).
	DefaultBranchProtection *config.Value[DefaultBranchProtectionState]
	// OrgCategoryOwnersCanAssign lets organization owners set their organization's category (site admins always can).
	OrgCategoryOwnersCanAssign *config.Value[bool]
	LogShipping                *config.Value[LogShippingState]
	AI                         *config.Value[AIState]
	AuditRetention             *config.Value[AuditRetentionState]
	DependencyGraph            *config.Value[DependencyGraphState]
	DependencyGraphConfig      *config.Value[DependencyGraphConfig]
	SecretScanning             *config.Value[SecretScanningState]
	SecretScanningConfig       *config.Value[SecretScanningConfig]
}

var (
	defaultConfig     *ConfigStruct
	defaultConfigOnce sync.Once
)

func initDefaultConfig() {
	config.SetCfgSecKeyGetter(&cfgSecKeyGetter{})
	defaultConfig = &ConfigStruct{
		Picture: &PictureStruct{
			DisableGravatar:       config.ValueJSON[bool]("picture.disable_gravatar").WithFileConfig(config.CfgSecKey{Sec: "picture", Key: "DISABLE_GRAVATAR"}),
			EnableFederatedAvatar: config.ValueJSON[bool]("picture.enable_federated_avatar").WithFileConfig(config.CfgSecKey{Sec: "picture", Key: "ENABLE_FEDERATED_AVATAR"}),
		},
		Repository: &RepositoryStruct{
			OpenWithEditorApps: config.ValueJSON[OpenWithEditorAppsType]("repository.open-with.editor-apps"),
		},
		Maintenance:                config.ValueJSON[MaintenanceState]("maintenance.state"),
		IPAllowlist:                config.ValueJSON[IPAllowlistState]("ip_allowlist.state").WithDefault(IPAllowlistState{ExemptAdmins: true}),
		OAuth2AppPolicy:            config.ValueJSON[OAuth2AppPolicyState]("oauth2.app_policy"),
		WebhookTypes:               config.ValueJSON[WebhookTypesState]("webhook.types"),
		RepoUnitPolicy:             config.ValueJSON[RepoUnitPolicyState]("repository.unit_policy").WithInvalid(RepoUnitPolicyState{Invalid: true}),
		PersonalRepos:              config.ValueJSON[PersonalReposState]("repository.personal_repos").WithInvalid(PersonalReposState{Mode: "invalid"}),
		DefaultBranchProtection:    config.ValueJSON[DefaultBranchProtectionState]("repository.default_branch_protection").WithInvalid(DefaultBranchProtectionState{Mode: DefaultBranchProtectionOn}),
		OrgCategoryOwnersCanAssign: config.ValueJSON[bool]("org_category.owners_can_assign"),
		LogShipping:                config.ValueJSON[LogShippingState]("log_shipping.destinations"),
		AI:                         config.ValueJSON[AIState]("ai.providers"),
		AuditRetention:             config.ValueJSON[AuditRetentionState]("audit.retention_days"),
		DependencyGraph:            config.ValueJSON[DependencyGraphState]("dependency_graph.enabled").WithInvalid(DependencyGraphState{Mode: "invalid"}),
		DependencyGraphConfig:      config.ValueJSON[DependencyGraphConfig]("dependency_graph.config").WithInvalid(DependencyGraphConfig{Invalid: true}),
		SecretScanning:             config.ValueJSON[SecretScanningState]("secret_scanning.enabled").WithInvalid(SecretScanningState{Mode: "invalid"}),
		SecretScanningConfig:       config.ValueJSON[SecretScanningConfig]("secret_scanning.config").WithInvalid(SecretScanningConfig{Invalid: true}),
	}
}

func Config() *ConfigStruct {
	defaultConfigOnce.Do(initDefaultConfig)
	return defaultConfig
}

type cfgSecKeyGetter struct{}

func (c cfgSecKeyGetter) GetValue(sec, key string) (v string, has bool) {
	if key == "" {
		return "", false
	}
	cfgSec, err := CfgProvider.GetSection(sec)
	if err != nil {
		log.Error("Unable to get config section: %q", sec)
		return "", false
	}
	cfgKey := ConfigSectionKey(cfgSec, key)
	if cfgKey == nil {
		return "", false
	}
	return cfgKey.Value(), true
}
