// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	actions_model "forgejo.org/models/actions"
	secret_model "forgejo.org/models/secret"
	actions_module "forgejo.org/modules/actions"

	"code.forgejo.org/forgejo/runner/v13/act/jobparser"
)

func getSecretsOfTask(ctx context.Context, task *actions_model.ActionTask) (map[string]string, error) {
	job := jobOfTask(task)
	secrets, err := getSecretsOfJob(ctx, job)
	if err != nil {
		return nil, err
	}
	if err := withSecureFileMasks(ctx, task, job, secrets); err != nil {
		return nil, err
	}
	secrets["GITHUB_TOKEN"] = task.Token
	secrets["GITEA_TOKEN"] = task.Token
	secrets["FORGEJO_TOKEN"] = task.Token
	return secrets, nil
}

// getSecretsOfJob returns the secrets of job. Secret references are resolved only for the secrets its payload names,
// unless it can read them another way; the outer job of a workflow call names those its secrets: mapping reads.
func getSecretsOfJob(ctx context.Context, job *actions_model.ActionRunJob) (map[string]string, error) {
	names, dynamic, err := actions_module.ReferencedSecrets(job.WorkflowPayload)
	return getSecretsOfJobNamed(secret_model.WithReferencedNames(ctx, names, err != nil || dynamic), job)
}

// getSecretsOfJobNamed is getSecretsOfJob with the references filtered as ctx says (secret_model.WithReferencedNames).
func getSecretsOfJobNamed(ctx context.Context, job *actions_model.ActionRunJob) (map[string]string, error) {
	isInnerWorkflowCall, err := job.IsWorkflowCallInnerJob()
	if err != nil {
		return nil, err
	}

	err = job.LoadRun(ctx)
	if err != nil {
		return nil, fmt.Errorf("failure to load job run: %w", err)
	}

	if isInnerWorkflowCall {
		secrets, err := getSecretsOfInnerWorkflowCall(ctx, job)
		if err != nil {
			return nil, err
		}
		return withEnvironmentSecrets(ctx, job, secrets)
	}

	if isForkRun(job.Run) {
		// ignore secrets for fork pull request, except GITHUB_TOKEN, GITEA_TOKEN and FORGEJO_TOKEN which are automatically generated.
		// for the tasks triggered by pull_request_target event, they could access the secrets because they will run in the context of the base branch
		// see the documentation: https://docs.github.com/en/actions/using-workflows/events-that-trigger-workflows#pull_request_target
		return map[string]string{}, nil
	}

	err = job.Run.LoadRepo(ctx)
	if err != nil {
		return nil, err
	}

	// the environment's secrets first: a reference of the same name that they override is then not asked for
	environmentSecrets, err := namedEnvironmentSecrets(ctx, job)
	if err != nil {
		return nil, err
	}
	jobSecrets, err := secret_model.FetchActionSecrets(secret_model.WithOverriddenNames(ctx, slices.Collect(maps.Keys(environmentSecrets))),
		job.Run.Repo.OwnerID, job.Run.Repo.GroupID, job.Run.RepoID)
	if err != nil {
		// Don't return error details, just in case they contain confidential details and error reaches a user;
		// FetchActionSecrets logs all errors to the server log.
		return nil, errors.New("failure to fetch secrets")
	}
	maps.Copy(jobSecrets, environmentSecrets)
	return jobSecrets, nil
}

// withEnvironmentSecrets adds the secrets of the environment that released the job that its payload names, which win
// over the others; a job of a reusable workflow gets those of its own payload.
func withEnvironmentSecrets(ctx context.Context, job *actions_model.ActionRunJob, secrets map[string]string) (map[string]string, error) {
	environmentSecrets, err := namedEnvironmentSecrets(ctx, job)
	if err != nil || len(environmentSecrets) == 0 {
		return secrets, err
	}
	if secrets == nil {
		secrets = make(map[string]string, len(environmentSecrets))
	}
	maps.Copy(secrets, environmentSecrets)
	return secrets, nil
}

// namedEnvironmentSecrets returns the secrets of the environment that released the job that its payload names; a job
// of a fork pull request gets none.
func namedEnvironmentSecrets(ctx context.Context, job *actions_model.ActionRunJob) (map[string]string, error) {
	if job.EnvironmentName == "" || isForkRun(job.Run) {
		return map[string]string{}, nil
	}
	// Only the environment secrets the job's own payload reads by name: a job that can read secrets another way
	// (toJSON(secrets), secrets[expr], secrets: inherit) gets none, so a step can't dump a secret it never names.
	names, dynamic, err := actions_module.ReferencedSecrets(job.WorkflowPayload)
	if err != nil || dynamic || len(names) == 0 {
		return map[string]string{}, nil
	}
	environmentSecrets, err := getEnvironmentSecrets(ctx, job)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(environmentSecrets, func(name, _ string) bool { return !slices.Contains(names, strings.ToUpper(name)) })
	return environmentSecrets, nil
}

func getSecretsOfInnerWorkflowCall(ctx context.Context, job *actions_model.ActionRunJob) (map[string]string, error) {
	// Workflow calls can have two different behaviours -- they can either have `secrets: inherit` in which case we get
	// the secrets of the caller and pass them in, or, they can have `secrets: { ... }` with key-values that need to be
	// evaluated in the context of the parent (that is, `${{ secret.example_secret }}` would reference `example_secret`
	// from the caller's secrets).
	//
	// In either case, we need the caller job's secrets, and we need the caller job's workflow definition to find out
	// how they wanted secrets defined for this workflow call.
	outerWorkflowCall, err := job.Run.FindOuterWorkflowCall(ctx, job)
	if err != nil {
		return nil, fmt.Errorf("failure to find outer workflow call: %w", err)
	}
	outerWorkflowPayload, err := outerWorkflowCall.DecodeWorkflowPayload()
	if err != nil {
		return nil, err
	}
	_, outerJob := outerWorkflowPayload.Job()
	if outerJob.InheritSecrets() {
		// the caller passes every secret on, so the references this job names are the ones to resolve (ctx), not
		// all of them: an unrelated reference that fails would fail the job
		return getSecretsOfJobNamed(ctx, outerWorkflowCall)
	}
	outerSecrets, err := getSecretsOfJob(ctx, outerWorkflowCall)
	if err != nil {
		return nil, err
	}

	// Gather all the data that is needed to perform an expression evaluation of the parent job's secrets context:
	err = outerWorkflowCall.LoadRun(ctx)
	if err != nil {
		return nil, fmt.Errorf("failure to load job's run: %w", err)
	}
	err = outerWorkflowCall.Run.LoadRepo(ctx)
	if err != nil {
		return nil, fmt.Errorf("failure to load run's repo: %w", err)
	}
	githubContext := generateGiteaContextForRun(outerWorkflowCall.Run)
	taskNeeds, err := FindTaskNeeds(ctx, outerWorkflowCall)
	if err != nil {
		return nil, fmt.Errorf("failure evaluating 'needs' for job: %w", err)
	}
	needs := make([]string, 0, len(taskNeeds))
	jobResults := make(map[string]string, len(taskNeeds))
	jobOutputs := make(map[string]map[string]string, len(taskNeeds))
	for jobID, n := range taskNeeds {
		qualified := string(jobID.ToLocal(job.JobNamespace))
		needs = append(needs, qualified)
		jobResults[qualified] = n.Result.String()
		jobOutputs[qualified] = n.Outputs
	}
	vars, err := actions_model.GetVariablesOfRun(ctx, job.Run)
	if err != nil {
		return nil, fmt.Errorf("failure evaluating 'vars' for run: %w", err)
	}

	var inputs map[string]any
	if outerWorkflowCall.Run.TriggerEvent == actions_module.GithubEventWorkflowDispatch {
		inputs = getRunInputs(outerWorkflowCall.Run)
	}

	jobSecrets := jobparser.EvaluateWorkflowCallSecrets(&jobparser.EvaluateWorkflowCallSecretsArgs{
		CallerWorkflow: outerWorkflowPayload,
		CallerSecrets:  outerSecrets,

		GitCtx:     githubContext,
		Vars:       vars,
		Needs:      needs,
		JobResults: jobResults,
		JobOutputs: jobOutputs,
		JobInputs:  inputs,
	})

	return jobSecrets, nil
}
