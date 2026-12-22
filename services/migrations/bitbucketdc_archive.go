// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"fmt"
	"net/http"

	"forgejo.org/modules/util"
)

// planBitbucketArchive adds the archiving of a repository in Bitbucket to the plan (--archive-source).
func planBitbucketArchive(report *BitbucketImportReport, ritem *BitbucketImportItem, archived bool) {
	item := &BitbucketImportItem{Kind: "archive", Bitbucket: ritem.Bitbucket, Name: ritem.Name, Status: BitbucketPlanned, bitbucketPermission: bitbucketPermission{parent: ritem}}
	if archived {
		item.set(BitbucketReused, "already archived in Bitbucket")
	}
	ritem.archive = item
	report.Items = append(report.Items, item)
}

// archiveBitbucketRepositories archives in Bitbucket the repositories of a project that are imported whole: created
// or reused, with no failed item of their own or of their project. Archiving makes a Bitbucket repository read-only;
// nothing is ever deleted. A refusal (no admin rights on the repository, open pull requests) or any other error is a
// warning: the item is skipped with the reason.
func archiveBitbucketRepositories(d *BitbucketDataCenterDownloader, project *BitbucketImportItem) {
	projectFailed := false
	failed := map[*BitbucketImportItem]bool{}
	for _, item := range project.perms {
		if item.Status != BitbucketFailed && item.Status != BitbucketConflict {
			continue
		}
		owner := item
		for owner.parent != nil {
			owner = owner.parent
		}
		if owner == project {
			projectFailed = true
		}
		failed[owner] = true
	}
	for _, ritem := range project.repos {
		item := ritem.archive
		if item == nil || item.Status != BitbucketPlanned {
			continue
		}
		switch {
		case ritem.Status != BitbucketCreated && ritem.Status != BitbucketReused:
			item.set(BitbucketSkipped, "not archived: the repository was not imported")
		case ritem.unclean || failed[ritem] || projectFailed:
			item.set(BitbucketSkipped, "not archived: an item of the repository or its project failed")
		default:
			status, msg, err := d.archiveRepository(ritem.key, ritem.slug)
			switch {
			case err != nil:
				item.set(BitbucketSkipped, "not archived: "+util.SanitizeCredentialURLs(err.Error()))
			case status == 0:
				item.set(BitbucketCreated, "archived in Bitbucket (read-only)")
			case msg != "":
				item.set(BitbucketSkipped, fmt.Sprintf("Bitbucket refused to archive it (status %d): %s", status, msg))
			case status == http.StatusUnauthorized || status == http.StatusForbidden:
				item.set(BitbucketSkipped, fmt.Sprintf("Bitbucket refused to archive it (status %d): the token needs admin rights on the repository", status))
			default:
				item.set(BitbucketSkipped, fmt.Sprintf("Bitbucket refused to archive it (status %d)", status))
			}
		}
	}
}
