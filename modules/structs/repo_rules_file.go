// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

// RulesFileValidateOption names the rules file (.gitdepo/rules.yaml) to check
type RulesFileValidateOption struct {
	// the content of a rules file to check; if empty, the rules file of `ref` is read from the repository
	Content string `json:"content"`
	// the branch whose rules file is checked when `content` is empty, as a pull request into it would read it
	// (its own file, else the default branch's); the default branch if empty
	Ref string `json:"ref"`
}

// RulesFileValidation is the result of checking a rules file
type RulesFileValidation struct {
	// the file was found and has no errors
	Valid bool `json:"valid"`
	// a file was given or found
	Found bool `json:"found"`
	// the branch the file was read from, empty when `content` was given or no file was found
	Branch string `json:"branch"`
	// the problems of the file; an invalid file blocks merges into the branches that read it
	Errors []string `json:"errors"`
}
