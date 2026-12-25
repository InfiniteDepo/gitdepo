// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package storage

import (
	"fmt"
	"io"
	"slices"

	"forgejo.org/modules/setting"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/minio/minio-go/v7"
)

// TieredStorage is an object storage that stores each object in a storage tier: the access tier of Azure Blob, the
// storage class of S3. An empty tier is the storage's default.
type TieredStorage interface {
	ObjectStorage
	SaveTier(path string, r io.Reader, size int64, tier string) (int64, error)
	// ObjectTier returns the tier the object is stored in.
	ObjectTier(path string) (string, error)
}

var (
	_ TieredStorage = &AzureBlobStorage{}
	_ TieredStorage = &MinioStorage{}
)

// tiers lists the tiers of each storage type, the first one online and the storage's usual default.
var tiers = map[setting.StorageType][]string{
	setting.AzureBlobStorageType: {"Hot", "Cool", "Cold", "Archive"},
	setting.MinioStorageType:     {"STANDARD", "STANDARD_IA", "GLACIER", "DEEP_ARCHIVE"},
}

// ValidTier reports whether tier is a tier of the storage type; the empty tier (the storage's default) always is.
func ValidTier(typ setting.StorageType, tier string) bool {
	return tier == "" || slices.Contains(tiers[typ], tier)
}

// OnlineTier is a tier of the storage type that is read without a rehydration or restore request.
func OnlineTier(typ setting.StorageType) string {
	if t := tiers[typ]; len(t) > 0 {
		return t[0]
	}
	return ""
}

// NewTieredStorage opens a storage of a type that supports tiers.
func NewTieredStorage(cfg *setting.Storage) (TieredStorage, error) {
	s, err := NewStorage(cfg.Type, cfg)
	if err != nil {
		return nil, err
	}
	t, ok := s.(TieredStorage)
	if !ok {
		return nil, fmt.Errorf("storage type %s has no storage tiers", cfg.Type)
	}
	return t, nil
}

// SaveTier saves a file in the access tier tier.
func (a *AzureBlobStorage) SaveTier(path string, r io.Reader, size int64, tier string) (int64, error) {
	var opts *azblob.UploadStreamOptions
	if tier != "" {
		t := blob.AccessTier(tier)
		opts = &azblob.UploadStreamOptions{AccessTier: &t}
	}
	rd := &countingReader{Reader: r}
	if _, err := a.client.UploadStream(a.ctx, a.cfg.Container, a.buildAzureBlobPath(path), rd, opts); err != nil {
		return 0, convertAzureBlobErr(err)
	}
	return rd.n, nil
}

// ObjectTier returns the access tier of a blob.
func (a *AzureBlobStorage) ObjectTier(path string) (string, error) {
	props, err := a.getBlobClient(a.buildAzureBlobPath(path)).GetProperties(a.ctx, nil)
	if err != nil {
		return "", convertAzureBlobErr(err)
	}
	if props.AccessTier == nil {
		return "", nil
	}
	return *props.AccessTier, nil
}

// SaveTier saves a file in the storage class tier.
func (m *MinioStorage) SaveTier(path string, r io.Reader, size int64, tier string) (int64, error) {
	return m.save(path, r, size, tier)
}

// ObjectTier returns the storage class of an object; S3 names none for STANDARD.
func (m *MinioStorage) ObjectTier(path string) (string, error) {
	info, err := m.client.StatObject(m.ctx, m.bucket, m.buildMinioPath(path), minio.StatObjectOptions{})
	if err != nil {
		return "", convertMinioErr(err)
	}
	if class := info.Metadata.Get("X-Amz-Storage-Class"); class != "" {
		return class, nil
	}
	return "STANDARD", nil
}
