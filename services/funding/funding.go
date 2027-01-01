// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPLv3-or-later

package funding

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/services/repopaths"

	"golang.org/x/net/idna"
)

// Returns a copy of the given URL, with its hostname converted into its
// punycode representation if needed.
func withASCIIHostname(url *url.URL) (*url.URL, error) {
	port := url.Port()

	// Punycode!
	hostname, err := idna.ToASCII(url.Hostname())
	if err != nil {
		return nil, err
	}

	// domain names are always lowercase
	hostname = strings.ToLower(hostname)

	newURL := *url

	// url.Hostname() removes brackets, so we replace them if the host had them before
	if strings.HasPrefix(newURL.Host, "[") {
		newURL.Host = "[" + hostname + "]"
	} else {
		newURL.Host = hostname
	}
	if port != "" {
		newURL.Host += ":" + port
	}

	return &newURL, nil
}

// Constructs a funding entry from the known funding providers config and the
// user-generated `input` string (i.e. as found in the repo funding config).
func getFundingEntry(provider *setting.FundingProviderConfig, input string) (*api.RepoFundingEntry, error) {
	input = strings.TrimSpace(input)

	if !provider.InputPattern.Match([]byte(input)) {
		return nil, BadInputError{Name: provider.Name, Pattern: provider.InputPattern}
	}

	// user input + provider.Template = funding entry value!
	rawValue := fmt.Sprintf(provider.Template, input)

	// Expecting (for now) that the value is to be treated as a URL
	if !strings.Contains(rawValue, "://") {
		// assume HTTPS before parsing (otherwise, url.Parse may think the *hostname* is the scheme!)
		rawValue = "https://" + rawValue
	}

	urlValue, err := url.Parse(rawValue) // value should parse as a URL; interpolation should never result in something invalid
	if err != nil {
		return nil, CannotParseURLError{Name: provider.Name, Err: err}
	}

	validSchemes := setting.Service.ValidSiteURLSchemes
	if !slices.Contains(validSchemes, urlValue.Scheme) {
		return nil, CannotParseURLError{Name: provider.Name, Err: &BadURLSchemeError{
			ValidSchemes: validSchemes,
			GivenScheme:  urlValue.Scheme,
		}}
	}

	urlValue, err = withASCIIHostname(urlValue)
	if err != nil {
		return nil, CannotParseURLError{Name: provider.Name, Err: err}
	}

	entry := new(api.RepoFundingEntry)
	entry.ProviderName = provider.Name
	entry.Value = urlValue.String()
	if provider.Name == "custom" {
		// "custom" entries are distinct from other funding providers in that their URL value is always displayed in full, including scheme and punycode transformations
		// (we ignore provider.Title here for "custom"'s special behavior)
		entry.Title = urlValue.String()
	} else {
		entry.Title = fmt.Sprintf(provider.Title, input)
	}

	return entry, nil
}

type RepoFunding struct {
	// The path to the web view of the repository's funding config file
	ConfigPath string

	// Funding options for the repository
	Entries []*api.RepoFundingEntry

	// Parsing issues, if any, from parsing the repository's funding config
	Errors []error
}

// ConfigErrors returns what is wrong in the content of a funding config.
func ConfigErrors(content []byte) []error {
	_, errs := getFundingFromBlob(content)
	return errs
}

// GetFundingFromDefaultBranch returns the funding for this repo: what the first of its funding config files on the
// default branch holds. gitRepo is its open repository, or nil.
func GetFundingFromDefaultBranch(ctx context.Context, r *repo_model.Repository, gitRepo *git.Repository) (*RepoFunding, error) {
	if r.IsEmpty {
		return nil, NotExistError{Repo: r}
	}
	settings, err := repopaths.DefaultBranchSettings(ctx, r, gitRepo)
	if err != nil {
		if git.IsErrNotExist(err) {
			return nil, NotExistError{Repo: r}
		}
		return nil, err
	}
	config := settings.Funding
	if config == nil || !config.IsFile() {
		// a folder or a submodule of that name is no funding config
		return nil, NotExistError{Repo: r}
	}
	content, err := repopaths.Content(ctx, r, gitRepo, config)
	if err != nil {
		return nil, err
	}
	data, errors := getFundingFromBlob(content)
	return &RepoFunding{
		ConfigPath: fmt.Sprintf("%s/src/branch/%s/%s", r.Link(), util.PathEscapeSegments(r.DefaultBranch), config.Path),
		Entries:    data,
		Errors:     errors,
	}, nil
}
