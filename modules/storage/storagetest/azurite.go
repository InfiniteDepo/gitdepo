// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package storagetest

import (
	"fmt"
	"os"
	"testing"
	"time"

	"forgejo.org/modules/setting"
)

// Azurite's well-known development account (see CLAUDE.md, "Azure storage tests")
const azuriteAccountKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="

// Azurite returns an Azure Blob storage on the Azurite at TEST_AZURITE_URL, and skips the test without it.
// The base path gets a unique folder, since Azurite keeps blobs between runs.
func Azurite(t testing.TB, container, basePath string) *setting.Storage {
	t.Helper()
	endpoint := os.Getenv("TEST_AZURITE_URL")
	if endpoint == "" {
		t.Skip("TEST_AZURITE_URL not set")
	}
	return &setting.Storage{
		Type: setting.AzureBlobStorageType,
		AzureBlobConfig: setting.AzureBlobStorageConfig{
			Endpoint:    "http://" + endpoint + "/devstoreaccount1/",
			AccountName: "devstoreaccount1",
			AccountKey:  azuriteAccountKey,
			Container:   container,
			BasePath:    fmt.Sprintf("%s%d/", basePath, time.Now().UnixNano()),
		},
	}
}

// Storage returns a minio storage on the fake S3 server s.
func (s *Server) Storage(bucket, basePath string) *setting.Storage {
	return &setting.Storage{
		Type: setting.MinioStorageType,
		MinioConfig: setting.MinioStorageConfig{
			Endpoint: s.URL.Host, AccessKeyID: "test", SecretAccessKey: "test", Bucket: bucket,
			BucketLookup: "path", Location: "us-east-1", BasePath: basePath, ChecksumAlgorithm: "default",
		},
	}
}
