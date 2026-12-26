// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"bytes"

	"forgejo.org/modules/util"

	"code.forgejo.org/forgejo/runner/v13/act/jobparser"
	"code.forgejo.org/forgejo/runner/v13/act/model"
	"go.yaml.in/yaml/v3"
)

const stickyKey = "sticky"

// Sticky fallbacks: what happens to the sticky jobs of a run when the runner it is pinned to is lost.
const (
	StickyFallbackFail = "fail" // the run fails (the default)
	StickyFallbackAny  = "any"  // the jobs go to the next matching runner
)

// JobSticky is the `sticky:` of a job, `sticky: true` or `sticky: {fallback: fail|any}`: the sticky jobs of a run all
// run on the runner that picked the first of them. jobparser drops the key, so JobParser puts it back into the job of
// every single workflow it returns, where GetJobSticky reads it.
type JobSticky struct {
	Fallback string `yaml:"fallback"`
}

// parseJobSticky reads the value of a `sticky:` key; nil means the job isn't sticky.
func parseJobSticky(id string, n *yaml.Node) (*JobSticky, error) {
	n = resolveAlias(n)
	switch n.Kind {
	case 0:
		return nil, nil //nolint:nilnil // no key: not sticky
	case yaml.ScalarNode:
		if n.ShortTag() == "!!null" {
			return nil, nil //nolint:nilnil // a null value: not sticky
		}
		var on bool
		if n.ShortTag() != "!!bool" || n.Decode(&on) != nil {
			break
		}
		if !on {
			return nil, nil //nolint:nilnil // sticky: false
		}
		return &JobSticky{Fallback: StickyFallbackFail}, nil
	case yaml.MappingNode:
		sticky := &JobSticky{Fallback: StickyFallbackFail}
		for i := 0; i+1 < len(n.Content); i += 2 {
			value := resolveAlias(n.Content[i+1])
			if n.Content[i].Value != "fallback" || value.Kind != yaml.ScalarNode {
				return nil, util.NewInvalidArgumentErrorf("job %q: sticky only takes a fallback", id)
			}
			switch v := value.Value; v {
			case StickyFallbackFail, StickyFallbackAny:
				sticky.Fallback = v
			default:
				return nil, util.NewInvalidArgumentErrorf("job %q: the sticky fallback must be %q or %q", id, StickyFallbackFail, StickyFallbackAny)
			}
		}
		return sticky, nil
	}
	return nil, util.NewInvalidArgumentErrorf("job %q: sticky must be true, false or a map with a fallback", id)
}

// resolveAlias returns the node an alias stands for.
func resolveAlias(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode && n.Alias != nil {
		return n.Alias
	}
	return n
}

// attachJobSticky reads the `sticky:` of every job of the workflow in content and sets it on the single workflows
// that were made of that job. The jobs of a reusable workflow are left out: their ids belong to another file.
func attachJobSticky(content []byte, workflows []*jobparser.SingleWorkflow) error {
	var raw struct {
		Jobs map[string]struct {
			Sticky yaml.Node `yaml:"sticky"`
			Uses   string    `yaml:"uses"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(content, &raw); err != nil {
		return util.NewInvalidArgumentErrorf("invalid sticky: %v", err)
	}
	stickies := make(map[string]*JobSticky, len(raw.Jobs))
	for id, job := range raw.Jobs {
		sticky, err := parseJobSticky(id, &job.Sticky)
		if err != nil {
			return err
		}
		if sticky != nil && job.Uses != "" {
			return util.NewInvalidArgumentErrorf("job %q calls a reusable workflow, so it can't be sticky", id)
		}
		stickies[id] = sticky
	}
	for _, sw := range workflows {
		id, _ := sw.Job()
		if sticky := stickies[id]; sticky != nil && sw.Metadata.WorkflowCallParent == "" {
			if err := setJobKey(sw, stickyKey, sticky); err != nil {
				return err
			}
		}
	}
	return nil
}

// GetJobSticky returns the `sticky:` of the job of sw, nil if it isn't sticky. It is gone after sw.SetJob.
func GetJobSticky(sw *jobparser.SingleWorkflow) (*JobSticky, error) {
	job := jobNode(sw)
	if job == nil {
		return nil, nil //nolint:nilnil // no job: not sticky
	}
	for i := 0; i+1 < len(job.Content); i += 2 {
		if job.Content[i].Value == stickyKey {
			id, _ := sw.Job()
			return parseJobSticky(id, job.Content[i+1])
		}
	}
	return nil, nil //nolint:nilnil // not sticky
}

// ReadWorkflowStrict is model.ReadWorkflow with the runner's strict schema, which doesn't know `sticky:`: the key is
// checked like JobParser does and taken out of the parsed jobs, which are then decoded as they are, so the line numbers
// of what is read and of a schema error stay those of the file.
func ReadWorkflowStrict(content []byte) (*model.Workflow, error) {
	var doc yaml.Node
	if yaml.Unmarshal(content, &doc) != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return model.ReadWorkflow(bytes.NewReader(content), true)
	}
	if err := attachJobSticky(content, nil); err != nil {
		return nil, err
	}
	found := false
	root := doc.Content[0]
	for i := 0; root.Kind == yaml.MappingNode && i+1 < len(root.Content); i += 2 {
		if jobs := root.Content[i+1]; root.Content[i].Value == "jobs" && jobs.Kind == yaml.MappingNode {
			for j := 1; j < len(jobs.Content); j += 2 {
				job := resolveAlias(jobs.Content[j])
				for k := 0; job.Kind == yaml.MappingNode && k+1 < len(job.Content); k += 2 {
					if job.Content[k].Value == stickyKey {
						job.Content = append(job.Content[:k:k], job.Content[k+2:]...)
						found = true
						break
					}
				}
			}
		}
	}
	if !found {
		return model.ReadWorkflow(bytes.NewReader(content), true)
	}
	w := new(model.WorkflowValidate)
	err := doc.Decode(w)
	return (*model.Workflow)(w), err
}
